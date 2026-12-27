package gui

import (
	"context"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// homeMigrateState holds the UI state for the global Mako home isolation
// migration dialog. UI goroutine only.
type homeMigrateState struct {
	Open          *ggui.StateValue[bool]
	TargetIsolate *ggui.StateValue[bool]
	Info          *ggui.StateValue[*protocol.AgentHomeInfo]
	CopyConfig    *ggui.StateValue[bool]
	MoveSessions  *ggui.StateValue[bool]
	Busy          *ggui.StateValue[bool]
	Err           *ggui.StateValue[string]
}

func newHomeMigrateState() *homeMigrateState {
	return &homeMigrateState{
		Open:          ggui.State(false),
		TargetIsolate: ggui.State(false),
		Info:          ggui.State((*protocol.AgentHomeInfo)(nil)),
		CopyConfig:    ggui.State(true),
		MoveSessions:  ggui.State(true),
		Busy:          ggui.State(false),
		Err:           ggui.State(""),
	}
}

// isolateHomeRow is the setting for every agent, under Settings ▸ Agents, that
// toggles Mako's isolated home directory (~/.mako/home) for all supported
// agents.
func isolateHomeRow(m *model) ggui.Widget {
	base, _ := agentspec.IsolatedHomeBase()
	on := ggui.Bind(func(read ggui.Read) bool {
		return read.Get(m.settings.IsolateHome)
	}, func(turn ggui.UI, v bool) {
		m.requestIsolateHome(v)
	})
	return row(
		T("Use isolated Mako home"),
		Tf("Store agent settings and Mako sessions under %s instead of the default home directory.", prettyPath(base)),
		ui.Switch(on, "").Name(T("Use isolated Mako home")),
	)
}

// requestIsolateHome inspects what changing Mako's global home isolation needs:
// blocks if any supported agent has running sessions, asks for migration if
// sessions or config exist in the source directories, or saves immediately if
// nothing exists yet.
func (m *model) requestIsolateHome(isolate bool) {
	linked := m.link != nil && m.link.isLinked()
	signal.Async(func() (*protocol.AgentHomeInfo, error) {
		if linked {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			c, err := m.link.client(ctx)
			if err == nil {
				return c.InspectAgentHome(ctx, &protocol.InspectAgentHome{Isolate: isolate})
			}
		}
		isoBase, _ := agentspec.IsolatedHomeBase()
		userHome, _ := os.UserHomeDir()
		fromDir, toDir := userHome, isoBase
		if !isolate {
			fromDir, toDir = isoBase, userHome
		}
		return &protocol.AgentHomeInfo{
			Supported: len(agentspec.IsolatableAgents()) > 0,
			FromDir:   fromDir,
			ToDir:     toDir,
		}, nil
	}, func(info *protocol.AgentHomeInfo, err error) {
		if err != nil {
			m.toaster.Push(ui.Toast(T("Could not inspect Mako home"), err.Error()).Destructive())
			return
		}
		if !info.GetSupported() {
			return
		}
		if info.GetRunningSessions() > 0 {
			m.toaster.Push(ui.Toast(
				T("Stop running agent sessions first"),
				Tf("%d agent session(s) are currently running. Stop them before switching Mako home.", info.GetRunningSessions()),
			).Destructive())
			return
		}
		if info.GetSavedSessions() > 0 || info.GetHasConfig() {
			h := m.settings.HomeMigrate
			signal.Set(h.TargetIsolate, isolate)
			signal.Set(h.Info, info)
			signal.Set(h.CopyConfig, info.GetHasConfig())
			signal.Set(h.MoveSessions, info.GetSavedSessions() > 0)
			signal.Set(h.Busy, false)
			signal.Set(h.Err, "")
			signal.Set(h.Open, true)
			return
		}
		m.persistIsolateHome(isolate)
	})
}

func (m *model) applyHomeMigration(migrate bool) {
	h := m.settings.HomeMigrate
	if signal.Peek(h.Busy) {
		return
	}
	isolate := signal.Peek(h.TargetIsolate)
	if !migrate {
		signal.Set(h.Open, false)
		m.persistIsolateHome(isolate)
		return
	}
	copyCfg := signal.Peek(h.CopyConfig)
	moveSess := signal.Peek(h.MoveSessions)
	if !copyCfg && !moveSess {
		signal.Set(h.Open, false)
		m.persistIsolateHome(isolate)
		return
	}
	if m.link == nil || !m.link.isLinked() {
		signal.Set(h.Err, T("Connect to the daemon before migrating data."))
		return
	}
	signal.Set(h.Busy, true)
	signal.Set(h.Err, "")
	signal.Async(func() (*protocol.AgentHomeMigrated, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return nil, err
		}
		return c.MigrateAgentHome(ctx, &protocol.MigrateAgentHome{
			Isolate:      isolate,
			CopyConfig:   copyCfg,
			MoveSessions: moveSess,
		})
	}, func(res *protocol.AgentHomeMigrated, err error) {
		signal.Set(h.Busy, false)
		if err != nil {
			signal.Set(h.Err, err.Error())
			return
		}
		signal.Set(h.Open, false)
		m.persistIsolateHome(isolate)
		if res.GetMovedSessions() > 0 {
			m.toaster.Push(ui.Toast(
				T("Mako home updated"),
				Tf("Moved %d Mako session(s).", res.GetMovedSessions()),
			))
		}
	})
}

func (m *model) persistIsolateHome(isolate bool) {
	signal.Set(m.settings.IsolateHome, isolate)
	m.editConfig("isolate_home", func(doc *config.Document) (config.MergeReport, error) {
		doc.Config.IsolateHome = isolate
		doc.MarkSection("isolate_home")
		return config.MergeReport{}, nil
	}, func(dst, saved *config.Config) { dst.IsolateHome = saved.IsolateHome }, func(_ config.EditResult, err error) {
		if err != nil {
			signal.Set(m.settings.HostNote, Tf("Could not save: %v", err))
			return
		}
		existing := slices.Collect(maps.Keys(signal.Peek(m.settings.AgentCatalogs)))
		slices.Sort(existing)
		m.settings.reconcileCatalogs(m.cfg)
		if m.link != nil && m.link.isLinked() {
			for _, agentName := range existing {
				m.loadAgentCatalog(agentName, true)
			}
		}
		signal.Set(m.settings.HostNote, T("Saved. Sessions started from now on use it."))
	})
}

func homeMigrateDialog(m *model) ggui.Widget {
	h := m.settings.HomeMigrate
	hasErr := ggui.Map(h.Err, func(s string) bool { return s != "" })
	body := ggui.Reactive(func() ggui.Widget {
		info := signal.Get(h.Info)
		isolate := signal.Get(h.TargetIsolate)
		if info == nil {
			return widget.EmptyBox()
		}
		desc := T("Mako will move its tracked sessions and copy configuration to its isolated home directory. Sessions outside Mako are left untouched.")
		if !isolate {
			desc = T("Mako will move its tracked sessions back to the default home directory.")
		}
		mono := ggui.TextStyle{Font: ggui.DefaultMonoFont(), Size: 11.5}
		paths := widget.Box(widget.Column(
			muted(widget.Text(Tf("From: %s", prettyPath(info.GetFromDir()))).Style(mono)),
			muted(widget.Text(Tf("To: %s", prettyPath(info.GetToDir()))).Style(mono)),
		).Gap(4).Stretch()).Fill(skin.Surface1).Border(1, skin.Border).Radius(8).Pad(10, 12)

		var checks []ggui.Widget
		if info.GetHasConfig() {
			checks = append(checks, ui.Checkbox(h.CopyConfig, T("Copy configuration and credentials")))
		}
		if info.GetSavedSessions() > 0 {
			checks = append(checks, ui.Checkbox(h.MoveSessions, Tf("Move Mako sessions (%d)", info.GetSavedSessions())))
		}
		rows := []ggui.Widget{
			muted(widget.Text(desc).Size(12.5)),
			paths,
		}
		if len(checks) > 0 {
			rows = append(rows, widget.Column(checks...).Gap(8).Stretch())
		}
		rows = append(rows,
			ggui.If(hasErr, func() ggui.Widget {
				return widget.TextOf(h.Err).Size(12).Color(skin.DotDown)
			}),
			widget.Row(
				ui.Button(T("Cancel"), func(turn ggui.UI) { turn.Set(h.Open, false) }).Outline().BindDisabled(h.Busy),
				widget.Spacer(),
				ui.Button(T("Switch without migrating"), func(ggui.UI) { m.applyHomeMigration(false) }).Outline().BindDisabled(h.Busy),
				ui.Button(T("Migrate & apply"), func(ggui.UI) { m.applyHomeMigration(true) }).BindDisabled(h.Busy),
			).Gap(8).Align(widget.AlignCenter),
		)
		return widget.Column(rows...).Gap(14).Stretch()
	})
	title := ggui.Reactive(func() ggui.Widget {
		txt := T("Use isolated Mako home?")
		if !signal.Get(h.TargetIsolate) {
			txt = T("Use default home directory?")
		}
		return widget.Text(txt).Size(15).Weight(ggui.WeightSemibold)
	})
	return surface.Present(h.Open, ui.Dialog("", skin.ScrollControls(widget.Column(title, body).Gap(12).Stretch())).CloseButton(false).Width(500))
}
