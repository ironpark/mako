package gui

import (
	"image/color"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestJobShare(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	told := func(state string, done, total uint32, ago time.Duration) *protocol.SessionInfo {
		return &protocol.SessionInfo{State: state, JobProgress: &protocol.JobProgress{Done: done, Total: total, At: protocol.Time(now.Add(-ago))}}
	}
	for name, c := range map[string]struct {
		s    *protocol.SessionInfo
		want float64
	}{
		"none":        {&protocol.SessionInfo{State: protocol.StateRunning}, 0},
		"no session":  {nil, 0},
		"no steps":    {told(protocol.StateRunning, 0, 0, 0), 0},
		"started":     {told(protocol.StateRunning, 0, 4, 0), 0},
		"part way":    {told(protocol.StateRunning, 1, 4, time.Hour), 0.25},
		"quiet":       {told(protocol.StateRunning, 1, 4, staleRowAfter+time.Minute), 0},
		"finished":    {told(protocol.StateRunning, 4, 4, time.Minute), 1},
		"long done":   {told(protocol.StateRunning, 4, 4, fullRowFor+time.Minute), 0},
		"past total":  {told(protocol.StateRunning, 9, 4, 0), 1},
		"not running": {told(protocol.StateExited, 1, 4, 0), 0},
	} {
		if got := jobShare(c.s, false, 0, now); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// The row of a finished job stays full until the user opens the agent, and is
// plain from then on.
func TestAFinishedRowStaysFullUntilLookedAt(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	m := newShortcutsTestModel(t)
	m.sessions.advanceMinute(now)
	s := &protocol.SessionInfo{Id: "ant000000", Name: "ant", NodeId: "n1", Agent: "claude", Project: "/w/app", State: protocol.StateRunning, Status: protocol.AgentWorking,
		StateSeq: 1, JobProgress: &protocol.JobProgress{Done: 4, Total: 4, At: protocol.Time(now)}}
	poll := func() {
		next := []*protocol.SessionInfo{proto.CloneOf(s)}
		m.noteStatus(next)
		signal.Set(m.sessions.Sessions, next)
	}
	poll()
	var shown float64
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Reactive(func() ggui.Widget {
			return rowProgress(m, "ant000000", "sidebar", false, widget.EmptyBox().Size(200, 40))
		})
	}, ggui.Sz(200, 40))
	defer p.Close()
	prev := rowFillPainted
	rowFillPainted = func(_ string, share float64) { shown = share }
	t.Cleanup(func() { rowFillPainted = prev })
	settle := func() float64 {
		for range 3 {
			p.Advance(rowFillDuration + 50*time.Millisecond)
			p.Frame()
		}
		return shown
	}
	if got := settle(); got != 1 {
		t.Fatalf("while the agent wraps up the row is at %v, want full", got)
	}
	s.Status, s.StateSeq, s.AttentionSeq = protocol.AgentDone, 2, 2
	poll()
	m.sessions.advanceMinute(now.Add(48 * time.Hour))
	if got := settle(); got != 1 {
		t.Fatalf("two days on, not looked at, the row is at %v, want full", got)
	}
	s.SeenSeq = 2
	poll()
	if got := settle(); got != 0 {
		t.Fatalf("looked at, the row is at %v, want plain", got)
	}
}

// An agent that ends its turn without telling of the last steps leaves no part
// filled row behind, looked at or not. One that waits on the user keeps it,
// and one back at work has it again.
func TestAnUnfinishedRowClearsWhenTheTurnEnds(t *testing.T) {
	at := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for _, left := range []time.Duration{0, 10 * time.Minute} {
		s := timedSession(at, left)
		for _, c := range []struct {
			status protocol.AgentStatus
			shows  bool
		}{
			{protocol.AgentWorking, true},
			{protocol.AgentWaiting, true},
			{protocol.AgentCompacting, true},
			{protocol.AgentDone, false},
			{protocol.AgentIdle, false},
			{protocol.AgentError, false},
			{protocol.AgentWorking, true},
			{"", true}, // tells nothing of its turns
		} {
			s.Status = c.status
			for _, unread := range []bool{false, true} {
				if got := jobShare(s, unread, time.Minute, at.Add(time.Minute)); (got > 0) != c.shows {
					t.Errorf("status %q, unread %v, %v left: the row is at %v, want it filled: %v", c.status, unread, left, got, c.shows)
				}
			}
		}
	}
}

// timedSession is an agent at work that told, at at, of one step in four done
// and of left to go.
func timedSession(at time.Time, left time.Duration) *protocol.SessionInfo {
	return &protocol.SessionInfo{Id: "ant000000", Name: "ant", NodeId: "n1", Agent: "claude", Project: "/w/app", State: protocol.StateRunning, Status: protocol.AgentWorking,
		JobProgress: &protocol.JobProgress{Done: 1, Total: 4, At: protocol.Time(at), LeftMs: left.Milliseconds()}}
}

// With an expected end, the fill creeps on between reports and the row says
// how long is left, while the agent works.
func TestATimedJobGoesOnBetweenReports(t *testing.T) {
	useEnglish(t)
	at := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s := timedSession(at, 10*time.Minute)
	last := jobShare(s, false, 0, at)
	if last != 0.25 {
		t.Fatalf("at the report the share is %v, want 0.25", last)
	}
	for _, worked := range []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute, 10 * time.Minute, time.Hour, 5 * time.Hour} {
		got := jobShare(s, false, worked, at.Add(worked))
		if got < last || got == 0.25 || got >= 1 {
			t.Fatalf("after %v the share is %v, was %v", worked, got, last)
		}
		last = got
	}
	s.Status = protocol.AgentWaiting
	if jobShare(s, false, time.Minute, at) <= 0.25 || jobLeft(s, time.Minute, at) != "" {
		t.Error("an agent that waits loses its fill, or counts down")
	}
	s.Status, s.JobProgress.Done, s.JobProgress.LeftMs = protocol.AgentWorking, 4, 0
	if jobShare(s, false, time.Minute, at) != 1 || jobLeft(s, 0, at) != "" {
		t.Error("a finished job is still timed")
	}
}

func TestTheTimeLeftReads(t *testing.T) {
	at := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		left   time.Duration
		en, ko string
	}{
		{-time.Second, "overdue", "예상보다 늦음"},
		{30 * time.Second, "<1m left", "1분 미만 남음"},
		{510 * time.Second, "~9m left", "약 9분 남음"},
		{10 * time.Minute, "~10m left", "약 10분 남음"},
		{time.Hour, "~1h left", "약 1시간 남음"},
		{90 * time.Minute, "~1h 30m left", "약 1시간 30분 남음"},
		{24 * time.Hour, "~1d left", "약 1일 남음"},
		{24*time.Hour + time.Minute, "~1d left", "약 1일 남음"},
		{47 * time.Hour, "~2d left", "약 2일 남음"},
	} {
		s := timedSession(at, 100*time.Hour)
		useEnglish(t)
		if got := jobLeft(s, 100*time.Hour-c.left, at); got != c.en {
			t.Errorf("%v: %q, want %q", c.left, got, c.en)
		}
		i18n.Set("ko")
		if got := jobLeft(s, 100*time.Hour-c.left, at); got != c.ko {
			t.Errorf("%v: %q, want %q", c.left, got, c.ko)
		}
	}
}

// The window times a job by its own clock, however far off the agent's
// machine is, stops while the agent waits, and never goes back when the
// daemon tells the work in whole minutes.
func TestAJobIsTimedByTheWindowsClock(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	m := newShortcutsTestModel(t)
	s := timedSession(now.Add(-15*time.Minute), 10*time.Minute) // its clock is 15 minutes behind
	id := s.GetId()
	poll := func(after time.Duration) time.Duration {
		now = now.Add(after)
		m.sessions.noteJobs([]*protocol.SessionInfo{s}, now)
		return m.sessions.jobClocks[id].read(now)
	}
	if got := poll(0); got != 0 {
		t.Fatalf("a job just told of was worked on for %v", got)
	}
	s.JobProgress.WorkedMs = time.Minute.Milliseconds()
	if got := poll(90 * time.Second); got != 90*time.Second {
		t.Fatalf("at work for 90s: %v", got)
	}
	s.Status = protocol.AgentWaiting
	poll(0)
	if got := poll(8 * time.Hour); got != 90*time.Second {
		t.Fatalf("waiting overnight counts as work: %v", got)
	}
	s.Status = protocol.AgentWorking
	poll(0)
	if got := poll(30 * time.Second); got != 2*time.Minute {
		t.Fatalf("back at work for 30s: %v, want 2m", got)
	}
	s.JobProgress.WorkedMs = (5 * time.Minute).Milliseconds()
	if got := poll(0); got != 5*time.Minute {
		t.Fatalf("behind the daemon: %v, want its 5m", got)
	}
	s.JobProgress = &protocol.JobProgress{Done: 2, Total: 4, At: protocol.Time(now), LeftMs: 1000}
	if got := poll(0); got != 0 {
		t.Fatalf("a new report is timed from %v", got)
	}
	s.JobProgress = nil
	if poll(0); len(m.sessions.jobClocks) != 0 {
		t.Fatal("the clock of a job gone stays")
	}
}

// A timed fill moves by itself, in steps: a window with nothing else to
// paint draws one frame for each, and none for a job without news too long.
func TestATimedRowFillStepsWithoutRepainting(t *testing.T) {
	m := newShortcutsTestModel(t)
	var shown float64
	prev := rowFillPainted
	rowFillPainted = func(_ string, share float64) { shown = share }
	t.Cleanup(func() { rowFillPainted = prev })
	p := ggui.NewWindowProbe(func() ggui.Widget {
		return ggui.Reactive(func() ggui.Widget {
			signal.Get(m.sessions.Sessions)
			return rowProgress(m, "ant000000", "sidebar", false, widget.EmptyBox().Size(200, 40))
		})
	}, ggui.Sz(200, 40))
	defer p.Close()
	p.Step(16 * time.Millisecond)
	report := func(s *protocol.SessionInfo) {
		m.sessions.noteJobs([]*protocol.SessionInfo{s}, ggui.ClockTime())
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s})
		p.Run(16*time.Millisecond, 100) // the glide to what was told
	}
	m.sessions.advanceMinute(ggui.ClockTime())
	report(timedSession(ggui.ClockTime(), 10*time.Minute))
	before := shown
	if before < 0.25 || before > 0.26 {
		t.Fatalf("the fill rests at %v, want 0.25", before)
	}
	frames := p.Idle(16*time.Millisecond, 20*time.Second)
	if n := len(frames); n < 9 || n > 12 {
		t.Fatalf("%d frames in 20s, want one for each of 10 steps", n)
	}
	if shown <= before {
		t.Fatalf("the fill stands at %v", shown)
	}

	report(timedSession(ggui.ClockTime().Add(-staleRowAfter-2*time.Minute), 10*time.Minute))
	if frames := p.Idle(16*time.Millisecond, 10*time.Second); shown != 0 || len(frames) != 0 {
		t.Fatalf("a stale job is at %v and paints %d frames in 10s", shown, len(frames))
	}
}

// The setting that turns the fill off turns the time left off with it, and a
// Space window's rows show both too.
func TestTheTimeLeftFollowsTheSetting(t *testing.T) {
	useEnglish(t)
	m := newShortcutsTestModel(t)
	signal.Update(m.Prefs, func(p prefs) prefs { p.Language = "en"; return p })
	s := timedSession(time.Now(), 10*time.Minute)
	m.sessions.noteJobs([]*protocol.SessionInfo{s}, time.Now())
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s})
	signal.Set(m.Spaces, spaceList{Spaces: []space{{ID: "sp-left", Name: "Left", Projects: []string{dirKey("n1", "/w/app")}}}})
	sw := m.openSpaceWindow("sp-left")
	for name, build := range map[string]func() ggui.Widget{
		"list": func() ggui.Widget {
			return ggui.Reactive(func() ggui.Widget {
				return agentRow(m, s, agentRowKey{}, false, "ant", agentTag{}, "", false)
			})
		},
		"space window": func() ggui.Widget { return spaceWindowRoot(m, sw) },
	} {
		for _, on := range []bool{true, false} {
			signal.Update(m.Prefs, func(p prefs) prefs { p.AgentProgress = on; return p })
			p := ggui.ProbeBuilder(build, ggui.Sz(1100, 700))
			p.Frame()
			if shown := strings.Contains(p.Semantics().String(), "~10m left"); shown != on {
				t.Errorf("%s: with the setting %v the time left shows: %v\n%s", name, on, shown, p.Semantics())
			}
			p.Close()
		}
	}
}

// The fill grows to what the agent tells next, goes on growing as its row is
// rebuilt meanwhile, and asks for no more frames once there.
func TestTheRowFillGrowsAsItsRowIsRebuilt(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()
	share, rebuilds := 0.2, ggui.State(0)
	var shown float64
	p := ggui.NewWindowProbe(func() ggui.Widget {
		return ggui.Reactive(func() ggui.Widget {
			signal.Get(rebuilds)
			return surface.Widget(&rowFill{child: widget.EmptyBox().Size(200, 40), id: "a", fill: rowFillColor(""), share: func() rowShare { return rowShare{Of: share} }, painted: func(s float64) { shown = s }})
		})
	}, ggui.Sz(200, 40))
	defer p.Close()
	step := func() ggui.WindowFrame { now = now.Add(16 * time.Millisecond); return p.Step(16 * time.Millisecond) }
	step()
	if shown != 0.2 {
		t.Fatalf("a row first shown fills to %v, want 0.2 at once", shown)
	}
	share = 0.6
	last := shown
	for i := range 12 {
		signal.Set(rebuilds, i+1)
		step()
		if shown < last {
			t.Fatalf("the fill went back from %v to %v", last, shown)
		}
		last = shown
	}
	if last <= 0.2 || last >= 0.6 {
		t.Fatalf("the fill is at %v part way, want between 0.2 and 0.6", last)
	}
	rested := false
	for range 100 {
		if fr := step(); !fr.Next && fr.Wake.IsZero() {
			rested = true
			break
		}
	}
	if !rested || shown != 0.6 {
		t.Fatalf("rested=%v at %v, want at 0.6", rested, shown)
	}
}

// The settings turn the fill off and pick its colour; a colour that is none
// is the theme's green.
func TestTheRowFillFollowsTheSettings(t *testing.T) {
	if p := defaultPrefs(); !p.AgentProgress || rowFillColor(p.AgentProgressColor) != skin.DiffAdded {
		t.Fatal("the fill is not on, in the theme's green, by default")
	}
	p := defaultPrefs()
	p.AgentProgressColor = "nonsense"
	if got := p.normalized().AgentProgressColor; got != "" {
		t.Fatalf("a colour that is none is kept: %q", got)
	}
	p.AgentProgressColor = "6AA7FF"
	if got := p.normalized().AgentProgressColor; got != "#6aa7ff" {
		t.Fatalf("colour was not canonicalised: %q", got)
	}
	if got := rowFillColor(p.normalized().AgentProgressColor); got != skin.Hex(0x6aa7ff) {
		t.Fatalf("the colour picked is not used: %v", got)
	}
	m := newShortcutsTestModel(t)
	signal.Update(m.Prefs, func(p prefs) prefs { p.AgentProgress = false; return p })
	row := widget.EmptyBox()
	if rowProgress(m, "a", "sidebar", false, row) != ggui.Widget(row) {
		t.Fatal("a row is filled with the setting off")
	}
}

// Only a finished job's row takes the colour of done: not one whose agent
// still wraps up, waits on the user, failed or has steps left.
func TestOnlyAFinishedRowIsDone(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		status   protocol.AgentStatus
		steps    uint32
		keepDone bool
		authErr  *protocol.AuthError
		want     rowShare
	}{
		"part way":         {protocol.AgentWorking, 1, false, nil, rowShare{Of: 0.25}},
		"wrapping up":      {protocol.AgentWorking, 4, false, nil, rowShare{Of: 1}},
		"finished":         {protocol.AgentDone, 4, false, nil, rowShare{Of: 1, Stage: rowDone}},
		"waiting":          {protocol.AgentWaiting, 4, false, nil, rowShare{Of: 1}},
		"in a team":        {protocol.AgentDone, 1, true, nil, rowShare{Of: 1, Stage: rowDone}},
		"tells no status":  {"", 4, false, nil, rowShare{Of: 1, Stage: rowDone}},
		"failed":           {protocol.AgentError, 4, false, nil, rowShare{Of: 1}},
		"signed out":       {protocol.AgentDone, 4, false, &protocol.AuthError{}, rowShare{Of: 1}},
		"team signed out":  {protocol.AgentDone, 1, true, &protocol.AuthError{}, rowShare{Of: 1}},
		"ended unfinished": {protocol.AgentDone, 1, false, nil, rowShare{}},
	} {
		m := newShortcutsTestModel(t)
		m.sessions.advanceMinute(now)
		next := []*protocol.SessionInfo{{Id: "ant000000", NodeId: "n1", Agent: "claude", State: protocol.StateRunning, Status: c.status, AuthError: c.authErr, StateSeq: 2, AttentionSeq: 2,
			JobProgress: &protocol.JobProgress{Done: c.steps, Total: 4, At: protocol.Time(now)}}}
		m.noteStatus(next)
		signal.Set(m.sessions.Sessions, next)
		if got := rowShareOf(m, "ant000000", c.keepDone); got != c.want {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
}

// The row of an agent whose dot shows an error, a question or work does not
// say that it is done, though its job was told of as finished.
func TestADoneRowAgreesWithItsDot(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	full := &protocol.JobProgress{Done: 4, Total: 4, At: protocol.Time(now)}
	signedOut := &protocol.AuthError{Summary: "signed out"}
	for name, c := range map[string]struct {
		s    *protocol.SessionInfo
		done [2]bool // in the list, and with keepDone
	}{
		"finished":            {&protocol.SessionInfo{Status: protocol.AgentDone, JobProgress: full}, [2]bool{true, true}},
		"at its prompt":       {&protocol.SessionInfo{Status: protocol.AgentIdle, JobProgress: full}, [2]bool{true, true}},
		"told no job":         {&protocol.SessionInfo{Status: protocol.AgentDone}, [2]bool{false, true}},
		"failed":              {&protocol.SessionInfo{Status: protocol.AgentError, JobProgress: full}, [2]bool{}},
		"signed out":          {&protocol.SessionInfo{Status: protocol.AgentDone, AuthError: signedOut, JobProgress: full}, [2]bool{}},
		"signed out, no job":  {&protocol.SessionInfo{Status: protocol.AgentDone, AuthError: signedOut}, [2]bool{}},
		"busy, no status":     {&protocol.SessionInfo{Busy: true, JobProgress: full}, [2]bool{}},
		"busy, at its prompt": {&protocol.SessionInfo{Status: protocol.AgentIdle, Busy: true, JobProgress: full}, [2]bool{}},
		"asks for approval":   {&protocol.SessionInfo{Status: protocol.AgentDone, Approval: &protocol.Approval{Tool: "Bash"}, JobProgress: full}, [2]bool{}},
	} {
		for i, keepDone := range []bool{false, true} {
			m := newShortcutsTestModel(t)
			m.sessions.advanceMinute(now)
			c.s.Id, c.s.NodeId, c.s.Agent, c.s.State, c.s.StateSeq, c.s.AttentionSeq = "ant000000", "n1", "claude", protocol.StateRunning, 2, 2
			next := []*protocol.SessionInfo{c.s}
			m.noteStatus(next)
			signal.Set(m.sessions.Sessions, next)
			if got := rowShareOf(m, c.s.Id, keepDone); (got.Stage == rowDone) != c.done[i] {
				t.Errorf("%s, keepDone %v: %+v beside dot %v, want done %v", name, keepDone, got, m.dotOf(c.s), c.done[i])
			}
		}
	}
}

// The row of an agent whose work is merged says so, looked at or not, until
// the agent is at work again; one pull request left open holds it back.
func TestARowWithItsWorkMergedCanGo(t *testing.T) {
	prs := func(states ...string) *protocol.AgentWork {
		w := &protocol.AgentWork{}
		for _, state := range states {
			w.PullRequests = append(w.PullRequests, &protocol.AgentPullRequest{State: state})
		}
		return w
	}
	waved := func(w *protocol.AgentWork) *protocol.AgentWork { w.CanClose = true; return w }
	for name, c := range map[string]struct {
		state, status string
		work          *protocol.AgentWork
		want          rowShare
	}{
		"merged":              {protocol.StateRunning, protocol.AgentIdle, prs("merged"), rowShare{Of: 1, Stage: rowMerged}},
		"closed":              {protocol.StateRunning, protocol.AgentIdle, prs("closed"), rowShare{Of: 1, Stage: rowMerged}},
		"stopped":             {protocol.StateStopped, "", prs("merged"), rowShare{Of: 1, Stage: rowMerged}},
		"one open":            {protocol.StateRunning, protocol.AgentIdle, prs("merged", "open"), rowShare{}},
		"not read yet":        {protocol.StateRunning, protocol.AgentIdle, prs(""), rowShare{}},
		"open, said to close": {protocol.StateRunning, protocol.AgentIdle, waved(prs("open")), rowShare{}},
		"said to close":       {protocol.StateRunning, protocol.AgentIdle, waved(prs()), rowShare{Of: 1, Stage: rowMerged}},
		"at work again":       {protocol.StateRunning, protocol.AgentWorking, prs("merged"), rowShare{}},
		"waits on the user":   {protocol.StateRunning, protocol.AgentWaiting, prs("merged"), rowShare{}},
		"told nothing":        {protocol.StateRunning, protocol.AgentIdle, nil, rowShare{}},
	} {
		m := newShortcutsTestModel(t)
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "ant000000", NodeId: "n1", Agent: "claude", State: c.state, Status: c.status, AgentWork: c.work}})
		if got := rowShareOf(m, "ant000000", false); got != c.want {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
}

// What is deleted with a session, or stops with it, keeps it from going too.
func TestARowWaitsForWhatGoesWithIt(t *testing.T) {
	merged := &protocol.AgentWork{PullRequests: []*protocol.AgentPullRequest{{State: "merged"}}}
	open := &protocol.AgentWork{PullRequests: []*protocol.AgentPullRequest{{State: "open"}}}
	child := func(state, status string, work *protocol.AgentWork) *protocol.SessionInfo {
		return &protocol.SessionInfo{Id: "child", NodeId: "n1", ParentSessionId: "parent", State: state, Status: status, AgentWork: work}
	}
	elsewhere := child(protocol.StateRunning, protocol.AgentWorking, nil)
	elsewhere.NodeId, elsewhere.ParentNodeId = "n2", "n1"
	another := child(protocol.StateRunning, protocol.AgentWorking, nil)
	another.ParentSessionId = ""
	partWay := child(protocol.StateRunning, protocol.AgentDone, nil)
	partWay.JobProgress = &protocol.JobProgress{Done: 1, Total: 3}
	signedOut := child(protocol.StateRunning, protocol.AgentDone, merged)
	signedOut.AuthError = &protocol.AuthError{Summary: "signed out"}
	for name, c := range map[string]struct {
		state string
		tasks []*protocol.BackgroundTask
		other *protocol.SessionInfo
		want  bool
	}{
		"nothing":                         {protocol.StateRunning, nil, nil, true},
		"a command that ended":            {protocol.StateRunning, []*protocol.BackgroundTask{{}}, nil, true},
		"a command that runs":             {protocol.StateRunning, []*protocol.BackgroundTask{{Running: true}}, nil, false},
		"an agent at rest":                {protocol.StateRunning, nil, child(protocol.StateRunning, protocol.AgentDone, nil), true},
		"an agent at work":                {protocol.StateRunning, nil, child(protocol.StateRunning, protocol.AgentWorking, nil), false},
		"an agent at work, once stopped":  {protocol.StateStopped, nil, child(protocol.StateRunning, protocol.AgentWorking, nil), false},
		"an agent at work elsewhere":      {protocol.StateRunning, nil, elsewhere, false},
		"an agent that waits on the user": {protocol.StateRunning, nil, child(protocol.StateRunning, protocol.AgentWaiting, nil), false},
		"an agent with work open":         {protocol.StateRunning, nil, child(protocol.StateStopped, "", open), false},
		"an agent with its work merged":   {protocol.StateRunning, nil, child(protocol.StateRunning, protocol.AgentDone, merged), true},
		"an agent with steps left":        {protocol.StateRunning, nil, partWay, false},
		"an agent that failed":            {protocol.StateRunning, nil, child(protocol.StateRunning, protocol.AgentError, nil), false},
		"an agent that failed, merged":    {protocol.StateRunning, nil, child(protocol.StateStopped, protocol.AgentError, merged), false},
		"an agent signed out":             {protocol.StateRunning, nil, signedOut, false},
		"an agent that can close":         {protocol.StateRunning, nil, child(protocol.StateRunning, protocol.AgentDone, &protocol.AgentWork{CanClose: true}), true},
		"an agent that told of more":      {protocol.StateRunning, nil, child(protocol.StateRunning, protocol.AgentDone, &protocol.AgentWork{}), false},
		"an agent it did not start":       {protocol.StateRunning, nil, another, true},
	} {
		m := newShortcutsTestModel(t)
		list := []*protocol.SessionInfo{{Id: "parent", NodeId: "n1", State: c.state, Tasks: c.tasks, AgentWork: merged}}
		if c.other != nil {
			list = append(list, c.other)
		}
		signal.Set(m.sessions.Sessions, list)
		if got := rowShareOf(m, "parent", false).Stage == rowMerged; got != c.want {
			t.Errorf("%s: can go: %v, want %v", name, got, c.want)
		}
		if c.other == nil || c.other.ParentSessionId == "" {
			continue
		}
		// As much holds for one that an agent at rest started in turn.
		between := child(protocol.StateRunning, protocol.AgentDone, nil)
		between.Id = "between"
		c.other.ParentSessionId, c.other.ParentNodeId = between.Id, between.NodeId
		signal.Set(m.sessions.Sessions, append(list, between))
		if got := rowShareOf(m, "parent", false).Stage == rowMerged; got != c.want {
			t.Errorf("%s, started by another: can go: %v, want %v", name, got, c.want)
		}
	}
}

// A row says that its job is finished, or that its session can be deleted,
// only when its dot is at rest.
func TestARowThatIsNotAtRestIsNotDone(t *testing.T) {
	for name, edit := range map[string]func(*protocol.SessionInfo){
		"failed":             func(s *protocol.SessionInfo) { s.Status = protocol.AgentError },
		"failed and stopped": func(s *protocol.SessionInfo) { s.State, s.Status = protocol.StateStopped, protocol.AgentError },
		"signed out and stopped": func(s *protocol.SessionInfo) {
			s.State, s.Status, s.AuthError = protocol.StateStopped, "", &protocol.AuthError{Summary: "signed out"}
		},
		"signed out": func(s *protocol.SessionInfo) {
			s.Status, s.AuthError = protocol.AgentDone, &protocol.AuthError{Summary: "signed out"}
		},
		"busy, tells no status":  func(s *protocol.SessionInfo) { s.Status, s.Busy = "", true },
		"busy, said it was idle": func(s *protocol.SessionInfo) { s.Status, s.Busy = protocol.AgentIdle, true },
	} {
		for _, work := range []*protocol.AgentWork{nil, {CanClose: true}, {PullRequests: []*protocol.AgentPullRequest{{State: protocol.PullRequestMerged}}}} {
			for _, keepDone := range []bool{false, true} {
				m := newShortcutsTestModel(t)
				s := &protocol.SessionInfo{Id: "ant000000", NodeId: "n1", Agent: "claude", State: protocol.StateRunning, StateSeq: 2, AttentionSeq: 2, AgentWork: work,
					JobProgress: &protocol.JobProgress{Done: 4, Total: 4, At: protocol.Time(m.sessions.peekMinute())}}
				edit(s)
				next := []*protocol.SessionInfo{s}
				m.noteStatus(next)
				signal.Set(m.sessions.Sessions, next)
				if got := rowShareOf(m, s.Id, keepDone); got.Stage != rowAtWork {
					t.Errorf("%s, work %v, keepDone %v: %+v", name, work, keepDone, got)
				}
			}
		}
	}
}

// A finished row keeps the fill's colour until one of its own is picked.
func TestTheDoneColourFollowsTheFill(t *testing.T) {
	m := newShortcutsTestModel(t)
	done := func(fill, done string) color.Color {
		signal.Update(m.Prefs, func(p prefs) prefs {
			p.AgentProgressColor, p.AgentDoneColor = fill, done
			return p.normalized()
		})
		p := signal.Peek(m.Prefs)
		return rowDoneColor(p.AgentProgressColor, p.AgentDoneColor)
	}
	for _, c := range []struct {
		fill, done string
		want       color.Color
	}{
		{"", "", skin.DiffAdded},
		{"#6aa7ff", "", skin.Hex(0x6aa7ff)},
		{"#6aa7ff", "A993FF", skin.Hex(0xa993ff)},
		{"#6aa7ff", "nonsense", skin.Hex(0x6aa7ff)},
	} {
		if got := done(c.fill, c.done); got != c.want {
			t.Errorf("fill %q, done %q: %v, want %v", c.fill, c.done, got, c.want)
		}
	}
	if got := rowMergedColor("#6aa7ff", "#a993ff", ""); got != skin.Hex(0xa993ff) {
		t.Errorf("a merged row with no colour of its own is in %v, want the done one", got)
	}
}

// Space windows show the progress fill in both detailed and compact rows and
// clear it once the minute clock moves past expiry.
func TestSpaceWindowShowsAndExpiresRowProgress(t *testing.T) {
	for _, compact := range []bool{false, true} {
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		m := newShortcutsTestModel(t)
		m.sessions.advanceMinute(now)
		signal.Update(m.Prefs, func(p prefs) prefs { p.AgentCompact = compact; return p })
		s := &protocol.SessionInfo{
			Id: "ant000000", Name: "ant", NodeId: "n1", Agent: "claude", Project: "/w/app", State: protocol.StateRunning,
			JobProgress: &protocol.JobProgress{Done: 4, Total: 4, At: protocol.Time(now)},
		}
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s})
		signal.Set(m.Spaces, spaceList{Spaces: []space{{ID: "sp-prog", Name: "Prog", Projects: []string{dirKey("n1", "/w/app")}}}})
		sw := m.openSpaceWindow("sp-prog")
		if sw == nil {
			t.Fatal("openSpaceWindow returned nil")
		}
		painted := map[string]float64{}
		prev := rowFillPainted
		rowFillPainted = func(id string, share float64) { painted[id] = share }
		t.Cleanup(func() { rowFillPainted = prev })
		p := ggui.ProbeBuilder(func() ggui.Widget { return spaceWindowRoot(m, sw) }, ggui.Sz(1100, 700))
		p.Frame()
		if got, ok := painted["ant000000"]; !ok || got != 1 {
			t.Fatalf("compact=%v: painted=%v, want ant000000=1", compact, painted)
		}
		clear(painted)
		m.sessions.advanceMinute(now.Add(fullRowFor + time.Minute))
		p.Advance(rowFillDuration + 50*time.Millisecond)
		p.Frame()
		p.Advance(rowFillDuration + 50*time.Millisecond)
		p.Frame()
		if got, ok := painted["ant000000"]; !ok || got != 0 {
			t.Fatalf("compact=%v: after expiry painted=%v, want ant000000=0", compact, painted)
		}
		p.Close()
	}
}

// Viewing a finished agent in a Space window marks it seen and clears its
// full row fill, without needing the main window to open it.
func TestFinishedRowClearsWhenViewedInSpaceWindow(t *testing.T) {
	now := time.Now()
	m := newShortcutsTestModel(t)
	m.sessions.advanceMinute(now)
	signal.Update(m.Prefs, func(p prefs) prefs { p.Language = "en"; return p })
	s := &protocol.SessionInfo{
		Id: "ant000000", Name: "ant", NodeId: "n1", Agent: "claude", Project: "/w/app",
		State: protocol.StateRunning, Status: protocol.AgentDone,
		JobProgress: &protocol.JobProgress{Done: 4, Total: 4, At: protocol.Time(now)},
	}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s})
	m.sessions.setUnread(map[string]bool{"ant000000": true})
	signal.Set(m.Spaces, spaceList{Spaces: []space{{ID: "sp-prog", Name: "Prog", Projects: []string{dirKey("n1", "/w/app")}}}})
	sw := m.openSpaceWindow("sp-prog")
	if sw == nil {
		t.Fatal("openSpaceWindow returned nil")
	}

	painted := map[string]float64{}
	prev := rowFillPainted
	rowFillPainted = func(id string, share float64) { painted[id] = share }
	t.Cleanup(func() { rowFillPainted = prev })
	p := ggui.ProbeBuilder(func() ggui.Widget { return spaceWindowRoot(m, sw) }, ggui.Sz(1100, 700))
	defer p.Close()
	p.Frame()
	if got := painted["ant000000"]; got != 1 {
		t.Fatalf("before viewing in Space window: painted=%v, want 1", got)
	}

	m.spaceWindowSelectSession(sw, "ant000000")
	if m.sessions.peekUnread()["ant000000"] {
		t.Fatal("unread mark was not cleared when viewed in Space window")
	}
	p.Advance(rowFillDuration + 50*time.Millisecond)
	p.Frame()
	p.Advance(rowFillDuration + 50*time.Millisecond)
	p.Frame()
	if got := painted["ant000000"]; got != 0 {
		t.Fatalf("after viewing in Space window: painted=%v, want 0", got)
	}
}

// Sidebar (keepDone=false) and team dock (keepDone=true) can paint the same
// finished-and-read session in the same window with opposing fill targets
// (0 vs 1). Separate retain scopes must let both settle cleanly without
// ping-ponging frames.
func TestRowProgressScopesDoNotThrashBetweenSidebarAndTeam(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()

	m := newShortcutsTestModel(t)
	m.sessions.advanceMinute(now)
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "parent", Agent: "claude", State: protocol.StateRunning},
		{Id: "kid", Agent: "codex", ParentSessionId: "parent", State: protocol.StateRunning, Status: protocol.AgentDone},
	})

	p := ggui.NewWindowProbe(func() ggui.Widget {
		return widget.Column(
			rowProgress(m, "kid", "sidebar", false, widget.EmptyBox().Size(200, 32)),
			rowProgress(m, "kid", "team:parent", true, widget.EmptyBox().Size(200, 32)),
		).Gap(4)
	}, ggui.Sz(240, 100))
	defer p.Close()

	// Settle initial transition frames.
	for range 4 {
		now = now.Add(rowFillDuration)
		p.Step(rowFillDuration)
	}
	// Once settled, subsequent frames must be skipped (no 0 <-> 1 ping-pong).
	for range 5 {
		now = now.Add(16 * time.Millisecond)
		if fr := p.Step(16 * time.Millisecond); fr.Painted != ggui.FrameSkipped {
			t.Fatalf("expected settled sidebar+team rows to skip frames, got %v", fr.Painted)
		}
	}
}

// Partially-filled rows render with direct SDF rounded gradients (zero offscreen
// ClipRoundRect layers) and zero steady-state allocations in rowFill.Paint for
// both untimed and timed creeping rows.
func TestRowFillPartialUsesZeroLayersAndZeroSteadyStateAllocs(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()

	// 1. Partially-filled row must allocate zero offscreen layers.
	img := ggfx.NewImage(200, 40)
	defer img.Deallocate()
	p := ggui.NewProbe(surface.Widget(&rowFill{
		child:  widget.EmptyBox().Size(200, 40),
		id:     "a",
		scope:  "sidebar",
		anchor: ggui.Anchor{ID: rowFillID{scope: "sidebar", session: "a"}},
		fill:   rowFillColor(""),
		done:   rowFillColor(""),
		share:  func() rowShare { return rowShare{Of: 0.45} },
	}), ggui.Sz(200, 40))
	defer p.Close()
	p.Draw(img)
	if got := p.Layers(); got != 0 {
		t.Fatalf("partial rowFill used %d offscreen layers, want 0", got)
	}

	// 2. Steady-state paints (both untimed and timed with unchanged Creeps)
	// must not box time.Time or rebuild gradients on every frame.
	for name, rs := range map[string]rowShare{
		"untimed": {Of: 0.45},
		"creeping": {
			Of:     0.45,
			Creeps: now.Add(-time.Minute),
			Next:   rowCreepEvery,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := &rowFill{
				child:  widget.EmptyBox().Size(200, 40),
				id:     "a",
				scope:  "sidebar",
				anchor: ggui.Anchor{ID: rowFillID{scope: "sidebar", session: "a"}},
				fill:   rowFillColor(""),
				done:   rowFillColor(""),
				share:  func() rowShare { return rs },
			}
			pr := ggui.NewProbe(surface.Widget(f), ggui.Sz(200, 40))
			defer pr.Close()
			pr.Frame()
			pr.Frame()
			if allocs := testing.AllocsPerRun(50, func() { pr.Frame() }); allocs > 2 {
				t.Fatalf("%s steady-state rowFill frame allocated %.1f allocs/run, want <= 2", name, allocs)
			}
		})
	}
}
