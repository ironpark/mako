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
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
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
	count := ggui.Derived(func(read ggui.Read) int {
		n := 0
		for _, list := range read.Get(state.sonarCount) {
			n += list
		}
		return n
	})
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		load := func() { m.countSonar(id, state) }
		signal.UntrackDo(load)
		return m.every(10*time.Second, load)
	})
	return ggui.View(count, func(n int) ggui.Widget {
		face := []ggui.Widget{icon("radar").Size(13).Color(skin.Muted), widget.Text(T("Sonar")).Size(12).Color(skin.Fg).NoWrap()}
		if n > 0 {
			face = append(face, muted(widget.Text(strconv.Itoa(n)).Size(11).Font(ggui.DefaultMonoFont()).NoWrap()))
		}
		button := ui.ButtonWith(widget.Row(face...).Gap(6).Align(widget.AlignCenter), func(turn ggui.UI) { turn.Set(state.sonarOpen, true) }).Ghost().Pad(3, 9).Name(T("Sonar"))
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
		signal.Set(state.sonarCount, counts)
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
	return surface.Present(state.sonarOpen, ui.Dialog("", body).Name(T("Sonar")).Compact().CloseButton(false).Width(1060))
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
			signal.Set(sv.supported, supported)
			if err != nil {
				signal.Set(sv.problem, nodeErr(err))
				return
			}
			signal.Set(sv.problem, "")
			signal.Set(sv.procs, got)
		})
		m.readSonarAgents(id, sv)
	}
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		mounted = true
		signal.UntrackDo(refresh)
		stop := m.every(sonarRefresh, refresh)
		return func() { mounted = false; stop() }
	})
	rows := ggui.Derived(func(read ggui.Read) []sonarRow {
		return sonarRows(m, id, read.Get(sv.procs), read.Get(sv.omp))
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
	filters := uitheme.Override(func(t *uitheme.Tokens) {
		t.Muted = skin.Surface3.In(uitheme.New(*t))
	}, tabs)
	s, _ := m.session(id)
	head := widget.Row(
		icon("radar").Size(21).Color(skin.AccentBright),
		widget.Text(T("Sonar")).Size(17).Weight(ggui.WeightSemibold).NoWrap(),
		widget.Shrinkable(muted(widget.Text(prettyPath(s.GetProject())).Size(11.5).Font(ggui.DefaultMonoFont()).NoWrap().Ellipsis())),
		widget.Spacer(),
		widget.Box(filters).Fill(skin.Sidebar).Pad(2).Radius(9),
		iconButton("x", T("Close"), func() { signal.Set(state.sonarOpen, false) }),
	).Gap(10).Align(widget.AlignCenter)
	shownRows := ggui.Derived(func(read ggui.Read) []sonarRow {
		all := read.Get(rows)
		view := read.Get(sv.view)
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
		return shown
	})
	table := ggui.Reactive(func() ggui.Widget {
		shown := signal.Get(shownRows)
		var lines []ggui.Widget
		for _, r := range shown {
			lines = append(lines, sonarLine(m, id, sv, r))
		}
		if len(shown) == 0 {
			lines = append(lines, widget.Box(muted(widget.Text(T("Nothing runs.")).Size(12))).Pad(14))
		}
		return skin.Scroll(widget.Column(lines...).Stretch())
	})
	note := ggui.Reactive(func() ggui.Widget {
		if p := signal.Get(sv.problem); p != "" {
			return widget.Text(p).Size(11.5).Color(skin.DotDown)
		}
		if !signal.Get(sv.supported) {
			return muted(widget.Text(T("This node cannot read its processes: its agents alone are listed.")).Size(11.5))
		}
		return sonarFooter(m, id, sv, signal.Get(shownRows))
	})
	return widget.Box(widget.Column(
		widget.Padding(widget.Column(head, ggui.Reactive(func() ggui.Widget { return sonarTotals(signal.Get(rows)) })).Gap(12).Stretch(), 14, 16),
		sonarHeader(), hline(), widget.Expanded(table), hline(),
		widget.Box(note).Pad(12, 16).Fill(skin.Surface1).Corners(ggui.Corners{BottomLeft: 12, BottomRight: 12}),
	).Stretch()).Height(680).Fill(skin.Surface0).Radius(12)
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
				next := maps.Clone(signal.Peek(sv.omp))
				if next == nil {
					next = map[string][]ompview.Subagent{}
				}
				next[sid] = list
				signal.Set(sv.omp, next)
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
	for _, a := range signal.Peek(m.chatState(sid).result).Chat.GetAgents() {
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
	tile := func(symbol, label, value, sub string) ggui.Widget {
		line := []ggui.Widget{widget.Text(value).Size(18).Weight(ggui.WeightSemibold).Font(ggui.DefaultMonoFont()).NoWrap()}
		if sub != "" {
			line = append(line, widget.Shrinkable(muted(widget.Text(sub).Size(11).NoWrap().Ellipsis())))
		}
		return widget.Expanded(widget.Box(widget.Column(
			widget.Row(icon(symbol).Size(14).Color(skin.AccentBright), widget.Shrinkable(muted(widget.Text(label).Size(11.5).NoWrap().Ellipsis()))).Gap(6).Align(widget.AlignCenter),
			widget.Row(line...).Gap(8).Align(widget.AlignBaseline),
		).Gap(6)).Pad(10, 14))
	}
	var bg string
	if background > 0 {
		bg = Tf("%d in the background", background)
	}
	tiles := []ggui.Widget{
		tile("bot", T("Agents"), strconv.Itoa(agents), ""),
		tile("git-fork", T("Subagents"), strconv.Itoa(subs), ""),
		tile("square-terminal", T("Processes"), strconv.Itoa(procs), bg),
		tile("server-cog", T("CPU in all"), percentText(cpu), ""),
		tile("layers", T("Memory in all"), memText(rss), ""),
	}
	strip := func(items []ggui.Widget) ggui.Widget {
		var cells []ggui.Widget
		for i, item := range items {
			if i > 0 {
				cells = append(cells, widget.EmptyBox().Size(1, 36).Fill(skin.BorderAccent))
			}
			cells = append(cells, item)
		}
		return widget.Box(widget.Row(cells...).Align(widget.AlignCenter)).Fill(skin.Surface1).Border(1, skin.Border).Radius(10)
	}
	return widget.Responsive(740, strip(tiles), widget.Column(strip(tiles[:3]), strip(tiles[3:])).Gap(6).Stretch())
}

// Keep the header and rows on the same breakpoints. Drop the least
// important columns first so a command always has room.
func sonarCells(name, status, compactStatus, cpu, mem, elapsed, pid, stop ggui.Widget) ggui.Widget {
	end := func(w float64, child ggui.Widget) ggui.Widget {
		return widget.Box(widget.Row(widget.Spacer(), child).Align(widget.AlignCenter)).Width(w)
	}
	line := func(cells ...ggui.Widget) ggui.Widget {
		return widget.Row(append([]ggui.Widget{widget.Expanded(name)}, cells...)...).Gap(12).Align(widget.AlignCenter)
	}
	status = widget.Box(status).Width(132)
	cpu, mem, stop = end(104, cpu), end(68, mem), end(44, stop)
	return widget.Responsive(810,
		line(status, cpu, mem, end(56, elapsed), end(54, pid), stop),
		widget.Responsive(630, line(status, cpu, mem, stop), line(compactStatus, cpu, stop)))
}

func sonarHeader() ggui.Widget {
	cell := func(s string) ggui.Widget {
		return muted(widget.Text(s).Size(11.5).Weight(ggui.WeightMedium).NoWrap())
	}
	return widget.Box(sonarCells(cell(T("Name")), cell(T("Status")), widget.EmptyBox().Width(7), cell(T("CPU")), cell(T("Memory")),
		cell(T("Elapsed")), cell("PID"), widget.EmptyBox())).Pad(8, 16)
}

func sonarMeter(share float64, tint color.Color) ggui.Widget {
	bar := widget.EmptyBox().Size(34*min(max(share, 0), 1), 4).Radius(2).Fill(tint)
	return widget.Box(widget.Align(bar).At(0, .5)).Size(34, 4).Fill(skin.Surface3).Radius(2)
}

func sonarBadge(label string) ggui.Widget {
	return widget.Box(muted(widget.Text(label).Size(10.5).NoWrap().Ellipsis())).Pad(2, 6).Fill(skin.Surface0).Border(1, skin.BorderAccent).Radius(5)
}

func sonarName(m *model, r sonarRow) ggui.Widget {
	var marker ggui.Widget
	name := widget.Text(r.Name).Size(12.5).NoWrap().Ellipsis()

	switch r.Kind {
	case sonarAgent:
		marker = widget.Box(widget.Center(agentGlyph(r.Note, skin.Fg).Size(12))).Size(22, 22).Fill(skin.Surface0).Border(1, skin.BorderAccent).Radius(6)
		name.Size(13.5).Weight(ggui.WeightSemibold)
	case sonarSub:
		marker = icon("git-fork").Size(14).Color(skin.Muted)
		name.Weight(ggui.WeightMedium)
	default:
		marker = icon("terminal").Size(13).Color(skin.Muted)
		name.Font(ggui.DefaultMonoFont()).Size(12)
	}
	parts := []ggui.Widget{marker, widget.Shrinkable(name)}
	if r.Background {
		parts = append(parts, widget.Box(widget.Text(T("Background")).Size(10.5).Color(skin.DotDone).NoWrap()).Pad(2, 6).Fill(skin.DotDone.Alpha(.11)).Radius(5))
	}
	if r.Kind == sonarAgent {
		if r.Note != "" && r.Note != r.Name {
			parts = append(parts, muted(widget.Text(r.Note).Size(11).NoWrap()))
		}
		u := signal.Get(m.chatState(r.Session).result).Chat.GetUsage()
		live := signal.Get(m.usageState(r.Session).usage)
		model := modelName(cmp.Or(u.GetModel(), live.GetModel()))
		if effort := cmp.Or(u.GetEffort(), live.GetEffort()); model != "" && effort != "" {
			model += " · " + effort
		}
		if model != "" {
			parts = append(parts, widget.Shrinkable(widget.Box(sonarBadge(model)).MaxWidth(155)))
		}
		if live.GetWindow() > 0 {
			u = live
		}
		if u.GetWindow() > 0 && u.GetContext() > 0 {
			share := float64(u.GetContext()) / float64(u.GetWindow())
			label := Tf("%d%% · %s / %s", u.GetContext()*100/u.GetWindow(), tokens(u.GetContext()), tokens(u.GetWindow()))
			parts = append(parts, sonarMeter(share, shareColor(share, skin.DotDone)), widget.Shrinkable(muted(widget.Text(label).Size(11).Font(ggui.DefaultMonoFont()).NoWrap().Ellipsis())))
		}
	} else if r.Note != "" {
		parts = append(parts, widget.Flexible(muted(widget.Text(r.Note).Size(11.5).NoWrap().Ellipsis())))
	}
	line := func(items []ggui.Widget, depth int) ggui.Widget {
		return widget.Padding(widget.Row(items...).Gap(7).Align(widget.AlignCenter), 0, 0, 0, float64(depth)*22)
	}
	compact := parts
	if r.Kind == sonarAgent {
		compact = parts[:2]
	} else if r.Background {
		compact = parts[:3]
	}
	return widget.Responsive(350, line(parts, min(r.Depth, 5)), line(compact, min(r.Depth, 2)))
}

func sonarStopButton(name string, stop func()) ggui.Widget {
	label := Tf("Stop %s", name)
	hover := ggui.State(false)
	symbol := ggui.View(hover, func(over bool) ggui.Widget {
		tint := pick(over, skin.DotDown, skin.Muted)
		return widget.Box(widget.Center(widget.EmptyBox().Size(7, 7).Fill(tint).Radius(1.5))).Size(16, 16).Radius(8).Border(1, tint)
	})
	button := ui.ButtonWith(symbol, signal.Action(stop)).Ghost().Pad(6).Radius(7).Name(label)
	return ui.Tooltip(widget.Pointer(button).OnHover(signal.Setter(hover)), label)
}

func sonarLine(m *model, id string, sv *sonarState, r sonarRow) ggui.Widget {
	number := func(s string) *widget.TextWidget {
		return widget.Text(s).Font(ggui.DefaultMonoFont()).Size(12).NoWrap()
	}
	var cpu ggui.Widget = muted(number("—"))
	mem, elapsed, pid := "—", "—", "—"
	if r.Stats {
		cpu = widget.Row(number(percentText(r.CPU)), sonarMeter(r.CPU/100, skin.AccentBright)).Gap(8).Align(widget.AlignCenter)
		mem = memText(r.RSS)
	}
	if r.Started.Unix() > 0 {
		elapsed = elapsedText(time.Since(r.Started))
	}
	if r.PID > 0 {
		pid = strconv.Itoa(int(r.PID))
	}
	var stop ggui.Widget = widget.EmptyBox()
	switch {
	case r.Stop != nil:
		stop = sonarStop(r.Name, r.Stop, sv)
	case r.Kind == sonarAgent && r.Session != id:
		stop = sonarStopButton(r.Name, func() { m.askKill(r.Session) })
	}
	label := r.Status
	if r.Kind == sonarAgent {
		s, _ := m.session(r.Session)
		if s.GetApproval() != nil && s.GetAuthError() == nil {
			label = T("Needs you")
		}
	}
	statusText := widget.Text(label).Size(11.5).NoWrap().Ellipsis()
	if r.Dot == skin.DotWaiting || r.Dot == skin.DotDown {
		statusText.Color(r.Dot)
	}
	status := ui.Tooltip(widget.Row(sizedDot(7, r.Dot), widget.Shrinkable(statusText)).Gap(6).Align(widget.AlignCenter), r.Status)
	row := sonarCells(sonarName(m, r), status, ui.Tooltip(sizedDot(7, r.Dot), r.Status), cpu, number(mem), number(elapsed), muted(number(pid)), stop)
	hover := ggui.State(false)
	face := ggui.Reactive(func() ggui.Widget {
		var bg color.Color = color.Transparent
		switch {
		case signal.Get(sv.selected) == r.Key:
			bg = skin.AccentBright.Alpha(.13)
		case signal.Get(hover):
			bg = skin.Surface3.Alpha(.65)
		case r.Kind == sonarAgent:
			bg = skin.Surface2.Alpha(.75)
		}
		return widget.Box(row).Height(pick(r.Kind == sonarAgent, 42.0, 35.0)).Pad(0, 16).Fill(bg)
	})
	selectRow := func() {
		signal.Update(sv.selected, func(key string) string { return pick(key == r.Key, "", r.Key) })
	}
	return widget.Pointer(widget.Tap(face, signal.Action(selectRow)).Cursor(ggui.CursorShapePointer)).OnHover(signal.Setter(hover))
}

// sonarStop is a stop button that runs stop, and says so while it does.
func sonarStop(name string, stop func(done func(error)), sv *sonarState) ggui.Widget {
	busy := ggui.State(false)
	return ggui.View(busy, func(b bool) ggui.Widget {
		if b {
			return ui.Tooltip(widget.Box(icon("loader-circle").Size(16)).Pad(6), T("Stopping…"))
		}
		return sonarStopButton(name, func() {
			signal.Set(busy, true)
			stop(func(err error) {
				signal.Set(busy, false)
				if err != nil {
					signal.Set(sv.problem, nodeErr(err))
				}
			})
		})
	})
}

// sonarFooter is what the selected row is: a process's whole command, or
// an agent's thread to open.
func sonarFooter(m *model, id string, sv *sonarState, rows []sonarRow) ggui.Widget {
	key := signal.Get(sv.selected)
	i := slices.IndexFunc(rows, func(r sonarRow) bool { return r.Key == key })
	if i < 0 {
		return widget.Row(icon("info").Size(14), widget.Expanded(muted(widget.Text(T("Pick a row to see its command or open its thread. Stopping the main turn leaves background work running.")).Size(11.5)))).Gap(8).Align(widget.AlignCenter)
	}
	r := rows[i]
	parts := []ggui.Widget{widget.Shrinkable(widget.Box(widget.Text(r.Name).Size(12).Weight(ggui.WeightSemibold).NoWrap().Ellipsis()).MaxWidth(240))}
	if r.Command != "" {
		parts = append(parts, widget.Expanded(muted(widget.Text(r.Command).Size(11.5).Font(ggui.DefaultMonoFont()).NoWrap().Ellipsis())))
	} else {
		parts = append(parts, widget.Spacer())
	}
	if r.Kind == sonarAgent && r.Session != id {
		state := m.chatState(id)
		parts = append(parts, ui.Button(T("Open its thread"), func(turn ggui.UI) {
			turn.Set(state.sonarOpen, false)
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
