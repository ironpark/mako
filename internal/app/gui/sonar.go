package gui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"image/color"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/ompview"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Sonar is what a session and the agents it spawned run, as one table: each
// agent, the subagents it has at work, and every process it started, with
// the processor and memory each spends. A process stops from its row, and
// so does an agent the session spawned; the session's own agent stops
// with it.

// sonarRefresh is how often an open Sonar asks again.
const sonarRefresh = 2 * time.Second

// sonarView is what the table shows: all of it, the agents alone, or the
// processes alone.
type sonarView int

const (
	sonarAll sonarView = iota
	sonarAgents
	sonarProcs
)

type sonarKind int

const (
	sonarAgent sonarKind = iota
	sonarSub
	sonarProc
	sonarTask // a background command no process was found for
)

// sonarRow is a row of the table.
type sonarRow struct {
	Kind    sonarKind
	Key     string
	Session string // the session it is of
	Depth   int
	Name    string
	Note    string
	Status  string
	Dot     color.Color
	Stats   bool // CPU and RSS say something
	CPU     float64
	RSS     uint64
	Started time.Time
	PID     int32
	Command string
	Leader  bool
	// Background marks the process an agent's background command runs
	// in, Claude Code's Bash with run_in_background.
	Background bool
	// Stop ends what the row is, a process or a subagent; nil where the
	// row stops no other way than its session does.
	Stop func(done func(error))
}

// sonarState is a session's Sonar's: what the nodes said last, by
// session, which a Sonar opened again shows until they answer anew.
type sonarState struct {
	procs *ggui.StateValue[map[string][]*protocol.SessionProcess]
	// omp are the subagents of the team's OMP sessions, as OMP lists them,
	// which a row can stop by their reference.
	omp       *ggui.StateValue[map[string][]ompview.Subagent]
	supported *ggui.StateValue[bool]
	view      *ggui.StateValue[sonarView]
	selected  *ggui.StateValue[string]
	problem   *ggui.StateValue[string]
}

func newSonarState() *sonarState {
	return &sonarState{
		procs:     ggui.State[map[string][]*protocol.SessionProcess](nil),
		omp:       ggui.State[map[string][]ompview.Subagent](nil),
		supported: ggui.State(true),
		view:      ggui.State(sonarAll),
		selected:  ggui.State(""),
		problem:   ggui.State(""),
	}
}

// sonarSessions are session id and the agents it spawned, still running.
func sonarSessions(m *model, id string) []string {
	ids := []string{id}
	for _, s := range teamOf(m.sessions.list(), id) {
		ids = append(ids, s.GetId())
	}
	return ids
}

// sonarButton opens session id's Sonar, saying how many processes its
// team runs, as last counted.
func sonarButton(m *model, id string, state *chatState) ggui.Widget {
	count := ggui.Derived(func() int {
		n := 0
		for _, list := range state.sonarCount.Get() {
			n += list
		}
		return n
	})
	ggui.Effect(func() ggui.Cleanup {
		load := func() { m.countSonar(id, state) }
		ggui.UntrackDo(load)
		return m.every(10*time.Second, load)
	})
	return ggui.View(count, func(n int) ggui.Widget {
		face := []ggui.Widget{icon("radar").Size(13).Color(skin.Muted), widget.Text(T("Sonar")).Size(12).Color(skin.Fg).NoWrap()}
		if n > 0 {
			face = append(face, muted(widget.Text(strconv.Itoa(n)).Size(11).Font(ggui.DefaultMonoFont()).NoWrap()))
		}
		button := ui.ButtonWith(widget.Row(face...).Gap(6).Align(widget.AlignCenter), func() { state.sonarOpen.Set(true) }).Ghost().Pad(3, 9).Name(T("Sonar"))
		return ui.Tooltip(button, T("What this session and its agents run"))
	})
}

// countSonar counts the processes session id's team runs, its agents
// aside, for the Sonar button.
func (m *model) countSonar(id string, state *chatState) {
	m.listSessionProcesses(sonarSessions(m, id), func(got map[string][]*protocol.SessionProcess, _ bool, err error) {
		if err != nil {
			return
		}
		counts := map[string]int{}
		for sid, list := range got {
			for _, p := range list {
				if !p.GetLeader() {
					counts[sid]++
				}
			}
		}
		state.sonarCount.Set(counts)
	})
}

// listSessionProcesses asks each node what its sessions of ids run, and
// gives done all the answers together; supported is false where a node
// cannot read its processes.
func (m *model) listSessionProcesses(ids []string, done func(map[string][]*protocol.SessionProcess, bool, error)) {
	byNode := map[string][]string{}
	for _, sid := range ids {
		s, ok := m.session(sid)
		if !ok || s.GetState() != protocol.StateRunning || !m.nodeHas(sid, protocol.RevisionSessionProcesses) {
			continue
		}
		byNode[s.GetNodeId()] = append(byNode[s.GetNodeId()], sid)
	}
	out := map[string][]*protocol.SessionProcess{}
	supported := true
	var firstErr error
	left := len(byNode)
	if left == 0 {
		done(out, supported, nil)
		return
	}
	for node, sids := range byNode {
		fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.SessionProcesses, error) {
			return c.ListSessionProcesses(ctx, &protocol.ListSessionProcesses{NodeId: m.remoteID(node), SessionIds: sids})
		}, func(r *protocol.SessionProcesses, err error) {
			// fetch answers on the UI's goroutine, one answer at a time.
			left--
			if err != nil {
				firstErr = cmp.Or(firstErr, err)
			} else {
				supported = supported && r.GetSupported()
				for _, list := range r.GetSessions() {
					out[list.GetSessionId()] = list.GetProcesses()
				}
			}
			if left == 0 {
				done(out, supported, firstErr)
			}
		})
	}
}

// killSessionProcess ends pid of session sid, and what is under it.
func (m *model) killSessionProcess(sid string, pid int32, done func(error)) {
	s, ok := m.session(sid)
	if !ok {
		done(fmt.Errorf("%s", T("The session is gone.")))
		return
	}
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.KillSessionProcessResult, error) {
		return c.KillSessionProcess(ctx, &protocol.KillSessionProcess{NodeId: m.remoteID(s.GetNodeId()), SessionId: sid, Pid: pid})
	}, func(_ *protocol.KillSessionProcessResult, err error) { done(err) })
}

// sonarDialog is session id's Sonar, while it is open.
func sonarDialog(m *model, id string, state *chatState) ggui.Widget {
	body := ggui.If(state.sonarOpen, func() ggui.Widget { return sonarBody(m, id, state) })
	return ui.Dialog(state.sonarOpen, body).Title(T("Sonar")).Width(1000)
}

func sonarBody(m *model, id string, state *chatState) ggui.Widget {
	sv := state.sonar
	mounted, loading := false, false
	refresh := func() {
		if !mounted || loading {
			return
		}
		loading = true
		m.listSessionProcesses(sonarSessions(m, id), func(got map[string][]*protocol.SessionProcess, supported bool, err error) {
			loading = false
			if !mounted {
				return
			}
			sv.supported.Set(supported)
			if err != nil {
				sv.problem.Set(nodeErr(err))
				return
			}
			sv.problem.Set("")
			sv.procs.Set(got)
		})
		m.readSonarAgents(id, sv)
	}
	ggui.Effect(func() ggui.Cleanup {
		mounted = true
		ggui.UntrackDo(refresh)
		stop := m.every(sonarRefresh, refresh)
		return func() { mounted = false; stop() }
	})
	rows := ggui.Derived(func() []sonarRow {
		return sonarRows(m, id, sv.procs.Get(), sv.omp.Get())
	})
	tabs := ui.ToggleGroup(sv.view).Options([]sonarView{sonarAll, sonarAgents, sonarProcs}).Format(func(v sonarView) string {
		switch v {
		case sonarAgents:
			return T("Agents")
		case sonarProcs:
			return T("Processes")
		}
		return T("All")
	}).Name(T("View"))
	s, _ := m.session(id)
	head := widget.Row(
		widget.Shrinkable(muted(widget.Text(prettyPath(s.GetProject())).Size(11.5).Font(ggui.DefaultMonoFont()).NoWrap().Ellipsis())),
		widget.Spacer(),
		tabs,
	).Gap(10).Align(widget.AlignCenter)
	table := ggui.Reactive(func() ggui.Widget {
		all := rows.Get()
		view := sv.view.Get()
		var shown []sonarRow
		for _, r := range all {
			proc := r.Kind == sonarProc || r.Kind == sonarTask
			switch {
			case view == sonarAgents && proc,
				view == sonarProcs && !proc:
				continue
			case view == sonarProcs:
				r.Depth = 0
			}
			shown = append(shown, r)
		}
		lines := []ggui.Widget{sonarHeader()}
		for _, r := range shown {
			lines = append(lines, sonarLine(m, id, sv, r))
		}
		if len(shown) == 0 {
			lines = append(lines, widget.Box(muted(widget.Text(T("Nothing runs.")).Size(12))).Pad(14))
		}
		return skin.Scroll(widget.Column(lines...).Stretch())
	})
	note := ggui.Reactive(func() ggui.Widget {
		if p := sv.problem.Get(); p != "" {
			return widget.Text(p).Size(11.5).Color(skin.DotDown)
		}
		if !sv.supported.Get() {
			return muted(widget.Text(T("This node cannot read its processes: its agents alone are listed.")).Size(11.5))
		}
		return sonarFooter(m, id, sv, rows.Get())
	})
	return widget.Box(widget.Column(
		head,
		ggui.Reactive(func() ggui.Widget { return sonarTotals(rows.Get()) }),
		widget.Expanded(widget.Box(table).Border(1, skin.Border).Radius(8)),
		note,
	).Gap(12).Stretch()).Height(600)
}

// readSonarAgents reads what the subagents of session id's team are at:
// an OMP session's as OMP lists them, which a row stops by reference; any
// other's from its conversation, read for an agent the window does not
// follow already.
func (m *model) readSonarAgents(id string, sv *sonarState) {
	for _, sid := range sonarSessions(m, id) {
		switch {
		case m.ompRPCControls(sid):
			ompAction(m, sid, "subagents.list", nil, func(list []ompview.Subagent, err error) {
				if err != nil {
					return
				}
				next := maps.Clone(ggui.Peek(sv.omp))
				if next == nil {
					next = map[string][]ompview.Subagent{}
				}
				next[sid] = list
				sv.omp.Set(next)
			})
		case sid != id:
			m.readChat(sid, "", m.chatState(sid), func() bool { return true })
		}
	}
}

// sonarRows are the rows of session id's team, from what its nodes said
// they run: each agent, its subagents at work, then the processes it
// started, each under the one that started it, and its background
// commands, on the processes they run in.
func sonarRows(m *model, id string, procs map[string][]*protocol.SessionProcess, omp map[string][]ompview.Subagent) []sonarRow {
	var out []sonarRow
	for i, sid := range sonarSessions(m, id) {
		s, ok := m.session(sid)
		if !ok {
			continue
		}
		depth := pick(i == 0, 0, 1)
		list := procs[sid]
		agent := sonarRow{
			Kind: sonarAgent, Key: "agent:" + sid, Session: sid, Depth: depth,
			Name:   sessionTitle(s, m.sessions.titles()[sid]),
			Note:   s.GetAgent(),
			Status: statusLabel(s), Dot: sonarDot(s),
		}
		for _, p := range list {
			agent.Stats = true
			agent.CPU += p.GetCpu()
			agent.RSS += p.GetRss()
			if p.GetLeader() {
				agent.PID, agent.Started, agent.Command = p.GetPid(), time.Unix(p.GetStartedAt(), 0), p.GetCommand()
			}
		}
		out = append(out, agent)
		if subs, ok := omp[sid]; ok {
			out = append(out, ompSubRows(m, sid, subs, depth+1)...)
		} else {
			out = append(out, chatSubRows(m, sid, depth+1)...)
		}
		rows := processRows(sid, list, depth+1)
		for i := range rows {
			pid := rows[i].PID
			rows[i].Stop = func(done func(error)) { m.killSessionProcess(sid, pid, done) }
		}
		out = append(out, onProcesses(sid, s.GetTasks(), rows, depth+1)...)
	}
	return out
}

// ompSubRows are an OMP session's subagents at work, each stopped by its
// reference.
func ompSubRows(m *model, sid string, subs []ompview.Subagent, depth int) []sonarRow {
	var out []sonarRow
	for _, a := range subs {
		if a.Status != ompview.SubagentRunning && a.Status != ompview.SubagentPending {
			continue
		}
		ref := a.SubagentRef
		note := a.Kind
		if a.ToolCalls > 0 {
			note = Tf("%d tool calls", a.ToolCalls)
		}
		out = append(out, sonarRow{
			Kind: sonarSub, Key: "sub:" + sid + ":" + ref.ID + ":" + ref.Run, Session: sid, Depth: depth,
			Name: cmp.Or(a.Description, a.ID, T("Subagent")), Note: note,
			Status: ompSubagentStatus(a.Status), Dot: skin.DotRunning,
			Stop: func(done func(error)) {
				ompAction(m, sid, "subagents.cancel", ref, func(r ompview.SubagentCancelResult, err error) {
					if err == nil && !r.Cancelled {
						err = errors.New(T("The subagent is no longer running."))
					}
					done(err)
				})
			},
		})
	}
	return out
}

// chatSubRows are the subagents a session's conversation says are at
// work, which no row stops: their agent stops them only all together.
func chatSubRows(m *model, sid string, depth int) []sonarRow {
	var out []sonarRow
	for _, a := range ggui.Peek(m.chatState(sid).result).Chat.GetAgents() {
		if !a.GetRunning() {
			continue
		}
		note := a.GetKind()
		if n := a.GetToolCalls(); n > 0 {
			note = Tf("%d tool calls", n)
		}
		out = append(out, sonarRow{
			Kind: sonarSub, Key: "sub:" + sid + ":" + a.GetId(), Session: sid, Depth: depth,
			Name: cmp.Or(a.GetDescription(), a.GetKind(), T("Subagent")), Note: note,
			Status: T("Working"), Dot: skin.DotRunning,
		})
	}
	return out
}

// onProcesses marks, among a session's process rows, the one each of its
// running background commands runs in: the first, and so the topmost, whose
// command line holds the command, as the shell the agent ran it in has it.
// A command found in none stands as a row of its own after them.
func onProcesses(sid string, tasks []*protocol.BackgroundTask, rows []sonarRow, depth int) []sonarRow {
	var lone []sonarRow
	for _, t := range tasks {
		if !t.GetRunning() {
			continue
		}
		key := taskKey(t.GetCommand())
		i := -1
		if key != "" {
			i = slices.IndexFunc(rows, func(r sonarRow) bool { return !r.Background && strings.Contains(r.Command, key) })
		}
		if i >= 0 {
			rows[i].Background, rows[i].Note = true, taskTitle(t)
			continue
		}
		lone = append(lone, sonarRow{
			Kind: sonarTask, Key: "task:" + sid + ":" + t.GetId(), Session: sid, Depth: depth,
			Name: taskTitle(t), Note: t.GetCommand(), Status: T("Running"), Dot: skin.DotRunning,
			Started: time.Unix(t.GetStarted(), 0), Command: t.GetCommand(), Background: true,
		})
	}
	return append(rows, lone...)
}

// taskKey is what of a background command a process's command line holds
// as the agent's shell was given it: its first line, up to a quote, which
// the shell's own quoting writes otherwise; "" where that is too short to
// tell one command from another.
func taskKey(cmd string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(cmd), "\n")
	if i := strings.IndexAny(line, "'\""); i >= 0 {
		line = line[:i]
	}
	line = strings.TrimSpace(line)
	if len(line) > 80 {
		line = line[:80]
	}
	if len(line) < 6 {
		return ""
	}
	return line
}

// processRows are a session's processes, its agent's aside, each under the
// one that started it, in the order they started; one whose parent is not
// the session's (it went off on its own) stands at depth.
func processRows(sid string, list []*protocol.SessionProcess, depth int) []sonarRow {
	in := map[int32]bool{}
	var leader int32
	for _, p := range list {
		in[p.GetPid()] = true
		if p.GetLeader() {
			leader = p.GetPid()
		}
	}
	kids := map[int32][]*protocol.SessionProcess{}
	var roots []*protocol.SessionProcess
	for _, p := range list {
		switch {
		case p.GetLeader():
		case p.GetPpid() == leader || !in[p.GetPpid()]:
			roots = append(roots, p)
		default:
			kids[p.GetPpid()] = append(kids[p.GetPpid()], p)
		}
	}
	byStart := func(a, b *protocol.SessionProcess) int {
		return cmp.Or(cmp.Compare(a.GetStartedAt(), b.GetStartedAt()), cmp.Compare(a.GetPid(), b.GetPid()))
	}
	var out []sonarRow
	seen := map[int32]bool{}
	var walk func([]*protocol.SessionProcess, int)
	walk = func(level []*protocol.SessionProcess, d int) {
		slices.SortFunc(level, byStart)
		for _, p := range level {
			if seen[p.GetPid()] {
				continue
			}
			seen[p.GetPid()] = true
			out = append(out, sonarRow{
				Kind: sonarProc, Key: "proc:" + sid + ":" + strconv.Itoa(int(p.GetPid())), Session: sid, Depth: d,
				Name: p.GetName(), Note: argsOf(p.GetCommand()), Status: T("Running"), Dot: skin.DotRunning,
				Stats: true, CPU: p.GetCpu(), RSS: p.GetRss(), Started: time.Unix(p.GetStartedAt(), 0),
				PID: p.GetPid(), Command: p.GetCommand(),
			})
			walk(kids[p.GetPid()], d+1)
		}
	}
	walk(roots, depth)
	return out
}

// sonarDot is the colour of session s's status.
func sonarDot(s *protocol.SessionInfo) color.Color {
	switch {
	case waitsOnUser(s):
		return skin.DotWaiting
	case s.GetStatus() == protocol.AgentWorking || s.GetStatus() == protocol.AgentCompacting:
		return skin.DotRunning
	case s.GetStatus() == protocol.AgentError:
		return skin.DotDown
	}
	return skin.Muted
}

// sonarTotals are the team's counts, and what all its processes spend.
func sonarTotals(rows []sonarRow) ggui.Widget {
	var agents, subs, procs, background int
	var cpu float64
	var rss uint64
	for _, r := range rows {
		if r.Background {
			background++
		}
		switch r.Kind {
		case sonarAgent:
			agents++
			cpu += r.CPU
			rss += r.RSS
		case sonarSub:
			subs++
		case sonarProc:
			procs++
		}
	}
	tile := func(label, value, sub string) ggui.Widget {
		line := []ggui.Widget{widget.Text(value).Size(16).Weight(ggui.WeightSemibold).Font(ggui.DefaultMonoFont()).NoWrap()}
		if sub != "" {
			line = append(line, muted(widget.Text(sub).Size(11).NoWrap()))
		}
		return widget.Expanded(widget.Box(widget.Column(
			muted(widget.Text(label).Size(11).NoWrap()),
			widget.Row(line...).Gap(8).Align(widget.AlignBaseline),
		).Gap(4)).Pad(10, 12).Fill(skin.Surface2).Radius(8))
	}
	var bg string
	if background > 0 {
		bg = Tf("%d in the background", background)
	}
	return widget.Row(
		tile(T("Agents"), strconv.Itoa(agents), ""),
		tile(T("Subagents"), strconv.Itoa(subs), ""),
		tile(T("Processes"), strconv.Itoa(procs), bg),
		tile(T("CPU in all"), percentText(cpu), ""),
		tile(T("Memory in all"), memText(rss), ""),
	).Gap(8)
}

// Sonar's columns, but the name's, which takes the rest.
const (
	sonarStatusW = 150
	sonarCPUW    = 92
	sonarMemW    = 84
	sonarTimeW   = 70
	sonarPIDW    = 64
	sonarStopW   = 64
)

func sonarHeader() ggui.Widget {
	cell := func(s string, w float64) ggui.Widget {
		return widget.Box(muted(widget.Text(s).Size(11).Weight(ggui.WeightMedium).NoWrap())).Width(w)
	}
	return widget.Box(widget.Row(
		widget.Expanded(muted(widget.Text(T("Name")).Size(11).Weight(ggui.WeightMedium).NoWrap())),
		cell(T("Status"), sonarStatusW), cell(T("CPU"), sonarCPUW), cell(T("Memory"), sonarMemW),
		cell(T("Elapsed"), sonarTimeW), cell("PID", sonarPIDW), cell("", sonarStopW),
	).Gap(8).Align(widget.AlignCenter)).Pad(8, 14).Fill(skin.Surface2.Alpha(0.5))
}

// sonarLine is row r, which selects it; its stop button ends a process, or
// an agent the session spawned.
func sonarLine(m *model, id string, sv *sonarState, r sonarRow) ggui.Widget {
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont(), Size: 11.5}
	var lead ggui.Widget
	switch r.Kind {
	case sonarAgent:
		s, _ := m.session(r.Session)
		lead = agentBadged(m, s, 20, 6)
	case sonarSub:
		lead = icon("git-fork").Size(13).Color(skin.Muted)
	default:
		lead = icon("terminal").Size(13).Color(skin.Muted)
	}
	name := widget.Text(r.Name).Size(12.5).NoWrap().Ellipsis()
	switch r.Kind {
	case sonarAgent:
		name = name.Weight(ggui.WeightSemibold)
	case sonarProc:
		name = name.Style(mono).Size(12)
	}
	// The name stands whole, up to a width; what follows it gives way.
	parts := []ggui.Widget{widget.Box().Width(float64(r.Depth) * 20), lead, widget.Box(name).MaxWidth(260)}
	if r.Background {
		parts = append(parts, widget.Box(widget.Text(T("Background")).Size(10.5).Color(skin.Muted).NoWrap()).Pad(1, 6).Border(1, skin.Border).Radius(4))
	}
	parts = append(parts, widget.Shrinkable(muted(widget.Text(r.Note).Size(11.5).NoWrap().Ellipsis())))
	nameCell := widget.Row(parts...).Gap(8).Align(widget.AlignCenter)
	dash := "—"
	cpu, mem, elapsed, pid := dash, dash, dash, dash
	if r.Stats {
		cpu, mem = percentText(r.CPU), memText(r.RSS)
	}
	if !r.Started.IsZero() && r.Started.Unix() > 0 {
		elapsed = elapsedText(time.Since(r.Started))
	}
	if r.PID > 0 {
		pid = strconv.Itoa(int(r.PID))
	}
	cpuCell := widget.Column(
		widget.Text(cpu).Style(mono).NoWrap(),
		widget.Box(widget.Align(widget.Box().Size(60*min(r.CPU/100, 1), 3).Radius(1.5).Fill(shareColor(min(r.CPU/100, 1), skin.AccentBright))).At(0, 0.5)).Size(60, 3).Radius(1.5).Fill(skin.Surface3),
	).Gap(3)
	var stop ggui.Widget = widget.Box()
	switch {
	case r.Stop != nil:
		stop = sonarStop(r.Name, r.Stop, sv)
	case r.Kind == sonarAgent && r.Session != id:
		stop = ui.Button(T("Stop"), func() { m.askKill(r.Session) }).Ghost().Pad(3, 8).Name(Tf("Stop %s", r.Name))
	}
	row := widget.Row(
		widget.Expanded(nameCell),
		widget.Box(widget.Row(sizedDot(7, r.Dot), widget.Shrinkable(widget.Text(r.Status).Size(11.5).NoWrap().Ellipsis())).Gap(6).Align(widget.AlignCenter)).Width(sonarStatusW),
		widget.Box(cpuCell).Width(sonarCPUW),
		widget.Box(widget.Text(mem).Style(mono).NoWrap()).Width(sonarMemW),
		widget.Box(widget.Text(elapsed).Style(mono).NoWrap()).Width(sonarTimeW),
		widget.Box(muted(widget.Text(pid).Style(mono).NoWrap())).Width(sonarPIDW),
		widget.Box(stop).Width(sonarStopW),
	).Gap(8).Align(widget.AlignCenter)
	return ggui.Reactive(func() ggui.Widget {
		on := sv.selected.Get() == r.Key
		face := widget.Box(row).Pad(6, 14).Fill(pick[color.Color](on, skin.Surface3, color.Transparent))
		return widget.Tap(face, func() { sv.selected.Set(pick(on, "", r.Key)) }).Cursor(ggui.CursorShapePointer)
	})
}

// sonarStop is a stop button that runs stop, and says so while it does.
func sonarStop(name string, stop func(done func(error)), sv *sonarState) ggui.Widget {
	busy := ggui.State(false)
	return ggui.View(busy, func(b bool) ggui.Widget {
		if b {
			return muted(widget.Text(T("Stopping…")).Size(11.5).NoWrap())
		}
		return ui.Button(T("Stop"), func() {
			busy.Set(true)
			stop(func(err error) {
				busy.Set(false)
				if err != nil {
					sv.problem.Set(nodeErr(err))
				}
			})
		}).Ghost().Pad(3, 8).Name(Tf("Stop %s", name))
	})
}

// sonarFooter is what the selected row is: a process's whole command, or
// an agent's thread to open.
func sonarFooter(m *model, id string, sv *sonarState, rows []sonarRow) ggui.Widget {
	key := sv.selected.Get()
	i := slices.IndexFunc(rows, func(r sonarRow) bool { return r.Key == key })
	if i < 0 {
		return muted(widget.Text(T("Pick a row to see its command or open its thread. Stopping the main turn leaves background work running.")).Size(11.5))
	}
	r := rows[i]
	parts := []ggui.Widget{widget.Text(r.Name).Size(12).Weight(ggui.WeightSemibold).NoWrap()}
	if r.Command != "" {
		parts = append(parts, widget.Expanded(muted(widget.Text(r.Command).Size(11.5).Font(ggui.DefaultMonoFont()).NoWrap().Ellipsis())))
	} else {
		parts = append(parts, widget.Spacer())
	}
	if r.Kind == sonarAgent && r.Session != id {
		state := m.chatState(id)
		parts = append(parts, ui.Button(T("Open its thread"), func() {
			state.sonarOpen.Set(false)
			m.openThread(id, r.Session)
		}).Ghost().Pad(3, 8))
	}
	return widget.Row(parts...).Gap(10).Align(widget.AlignCenter)
}

// argsOf is a command line's arguments, its executable's path left off:
// the name beside them says what runs.
func argsOf(command string) string {
	_, args, _ := strings.Cut(command, " ")
	return args
}

// elapsedText is how long a process has run, in seconds under a minute.
func elapsedText(d time.Duration) string {
	if d < time.Minute {
		return Tf("%ds", max(int(d.Seconds()), 0))
	}
	return untilText(d)
}

// percentText is a share of a core, as a percentage.
func percentText(p float64) string { return fmt.Sprintf("%.1f%%", p) }

// memText is n bytes of memory.
func memText(n uint64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.0f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
}
