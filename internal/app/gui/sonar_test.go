package gui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A session's processes stand each under the one that started it, in the
// order they started; one that went off on its own stands under the agent.
func TestProcessesStandUnderWhatStartedThem(t *testing.T) {
	list := []*protocol.SessionProcess{
		{Pid: 10, Ppid: 1, Name: "claude", Leader: true, StartedAt: 1},
		{Pid: 11, Ppid: 10, Name: "sh", StartedAt: 3},
		{Pid: 12, Ppid: 11, Name: "go", StartedAt: 4},
		{Pid: 13, Ppid: 1, Name: "server", StartedAt: 5},
		{Pid: 14, Ppid: 10, Name: "rg", StartedAt: 2},
	}
	var got []string
	for _, r := range processRows("s", list, 1) {
		got = append(got, fmt.Sprintf("%d:%s", r.Depth, r.Name))
	}
	if strings.Join(got, " ") != "1:rg 1:sh 2:go 1:server" {
		t.Fatalf("rows %v", got)
	}
}

// Sonar lists a session's agent with all its processes spend, the agents
// it spawned under it, and what each runs under each.
func TestSonarListsATeamAndWhatItRuns(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s", Agent: "claude", Name: "main", Project: "/tmp", State: protocol.StateRunning, Status: protocol.AgentWorking},
		{Id: "k", Agent: "codex", Name: "probe", State: protocol.StateRunning, Status: protocol.AgentWaiting, ParentSessionId: "s"},
	})
	procs := map[string][]*protocol.SessionProcess{
		"s": {{Pid: 10, Leader: true, Cpu: 5, Rss: 100 << 20, StartedAt: 1}, {Pid: 11, Ppid: 10, Name: "go", Cpu: 95, Rss: 400 << 20, StartedAt: 2}},
		"k": {{Pid: 20, Leader: true, Cpu: 1, Rss: 50 << 20, StartedAt: 3}},
	}
	rows := sonarRows(m, "s", procs, nil)
	var got []string
	for _, r := range rows {
		got = append(got, fmt.Sprintf("%d:%s:%d:%.0f", r.Depth, r.Name, r.PID, r.CPU))
	}
	if strings.Join(got, " ") != "0:main:10:100 1:go:11:95 1:probe:20:1" {
		t.Fatalf("rows %v", got)
	}

	p := ggui.ProbeBuilder(func() ggui.Widget { return sonarTotals(rows) }, ggui.Sz(900, 100))
	defer p.Close()
	p.Frame()
	page := p.Semantics().String()
	for _, want := range []string{"101.0%", "550 MB"} {
		if !strings.Contains(page, want) {
			t.Fatalf("totals lack %q:\n%s", want, page)
		}
	}
}

// A background command marks the process it runs in, the shell the agent
// ran it in rather than what the shell started; one found in no process
// stands as a row of its own.
func TestABackgroundCommandMarksTheProcessItRunsIn(t *testing.T) {
	tasks := []*protocol.BackgroundTask{
		{Id: "b1", Command: "go test ./internal/app/gui/... 2>&1 | tail -20", Description: "Run the GUI tests", Running: true},
		{Id: "b2", Command: "pnpm dev --port 5173", Running: true},
		{Id: "b3", Command: "sleep 1", Running: false},
	}
	rows := processRows("s", []*protocol.SessionProcess{
		{Pid: 10, Leader: true},
		{Pid: 11, Ppid: 10, Name: "zsh", Command: "/bin/zsh -c -l source /tmp/snapshot.sh && eval 'go test ./internal/app/gui/... 2>&1 | tail -20' < /dev/null", StartedAt: 1},
		{Pid: 12, Ppid: 11, Name: "go", Command: "/usr/local/go/bin/go test ./internal/app/gui/...", StartedAt: 2},
	}, 1)
	var got []string
	for _, r := range onProcesses("s", tasks, rows, 1) {
		got = append(got, fmt.Sprintf("%s:%v:%s", r.Name, r.Background, r.Note))
	}
	want := "zsh:true:Run the GUI tests go:false:test ./internal/app/gui/... pnpm dev --port 5173:true:pnpm dev --port 5173"
	if strings.Join(got, " ") != want {
		t.Fatalf("rows\n %v\nwant\n %v", strings.Join(got, " "), want)
	}
}

// Selecting a process reveals its command. The nested stop button must
// consume its own click without toggling the selection, even when narrow.
func TestSonarProcessActions(t *testing.T) {
	for _, width := range []float64{480, 720, 1040} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			sv := newSonarState()
			stops := 0
			r := sonarRow{
				Kind: sonarProc, Key: "proc:s:42", Name: "worker", Depth: 8,
				Note: strings.Repeat("argument ", 40), Stats: true, CPU: 123.4,
				Status: T("Running"), Dot: skin.DotRunning,
				Stop: func(done func(error)) {
					stops++
					done(nil)
				},
			}
			p := ggui.ProbeBuilder(func() ggui.Widget { return sonarLine(nil, "s", sv, r) }, ggui.Sz(width, 35))
			defer p.Close()
			p.Frame()
			p.Click(ggui.Pt(32, 17))
			p.Frame()
			if signal.Get(sv.selected) != r.Key || stops != 0 {
				t.Fatalf("row click selected %q, stopped %d", signal.Get(sv.selected), stops)
			}
			button, ok := p.Semantics().Find(ggui.RoleButton, Tf("Stop %s", r.Name))
			if !ok {
				t.Fatal(p.Semantics())
			}
			p.Click(button.Rect.Center())
			p.Frame()
			if signal.Get(sv.selected) != r.Key || stops != 1 {
				t.Fatalf("button click selected %q, stopped %d", signal.Get(sv.selected), stops)
			}
		})
	}
}
