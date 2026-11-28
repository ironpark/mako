package gui

import (
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/config"
	"github.com/ironpark/mako/internal/protocol"
)

func TestStatusOutOfViewIsUnread(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.Prefs.Update(func(p prefs) prefs { p.Notify = false; return p })
	at := time.Now()
	shown := &protocol.SessionInfo{Id: "a", State: protocol.StateRunning, Status: protocol.AgentWorking, StatusAt: timestamppb.New(at)}
	hidden := &protocol.SessionInfo{Id: "b", State: protocol.StateRunning, Status: protocol.AgentWorking, StatusAt: timestamppb.New(at)}
	m.Sessions.Set([]*protocol.SessionInfo{shown, hidden})
	// show puts a tab in view without a daemon to attach it to.
	show := func(id string) {
		m.editLayout(func(root *layoutNode) int {
			g := root.groups()[0]
			if !slices.Contains(g.Tabs, id) {
				g.insert(id, len(g.Tabs))
			}
			g.Active = id
			return g.ID
		})
	}
	show("a")

	// The next listing, as a poll brings it: new messages.
	shown, hidden = proto.CloneOf(shown), proto.CloneOf(hidden)
	shown.Status, shown.StatusAt = protocol.AgentDone, timestamppb.New(at.Add(time.Second))
	hidden.Status, hidden.StatusAt = protocol.AgentDone, timestamppb.New(at.Add(time.Second))
	next := []*protocol.SessionInfo{shown, hidden}
	m.noteStatus(next)
	m.Sessions.Set(next)
	if u := ggui.Peek(m.Unread); u["a"] || !u["b"] {
		t.Fatalf("unread %v", u)
	}
	if m.dotOf(hidden) != dotDone || m.dotOf(shown) != dotRest {
		t.Fatalf("dots %v %v", m.dotOf(hidden), m.dotOf(shown))
	}
	// An approval shows amber, whether or not it was seen.
	shown.Approval = &protocol.Approval{Id: "x", Tool: "Bash"}
	if m.dotOf(shown) != dotWaiting {
		t.Fatal("approval not shown")
	}
	// Looking at it clears the mark.
	show("b")
	m.seen()
	if ggui.Peek(m.Unread)["b"] {
		t.Fatal("seen session still unread")
	}
	// A session gone takes its mark with it.
	m.Unread.Set(map[string]bool{"gone": true})
	m.noteStatus(next)
	if len(ggui.Peek(m.Unread)) != 0 {
		t.Fatalf("unread %v", ggui.Peek(m.Unread))
	}
}

// A session whose daemon numbers its status is unread as that daemon
// says, whatever this window saw of it between its polls; looked at in
// another window, it is read here too.
func TestNumberedAttentionIsTheDaemons(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.Prefs.Update(func(p prefs) prefs { p.Notify = false; return p })
	started := timestamppb.Now()
	s := &protocol.SessionInfo{Id: "b", State: protocol.StateRunning, Status: protocol.AgentWorking, StartedAt: started, StateSeq: 1}
	m.Sessions.Set([]*protocol.SessionInfo{s})
	// Done and at work again between two polls: the work is all the poll
	// shows, and the turn done unread all the same.
	next := proto.CloneOf(s)
	next.StateSeq, next.AttentionSeq = 3, 2
	m.noteStatus([]*protocol.SessionInfo{next})
	m.Sessions.Set([]*protocol.SessionInfo{next})
	if !ggui.Peek(m.Unread)["b"] {
		t.Fatal("a turn done between polls was missed")
	}
	// Seen in another window.
	seen := proto.CloneOf(next)
	seen.SeenSeq = 2
	m.noteStatus([]*protocol.SessionInfo{seen})
	m.Sessions.Set([]*protocol.SessionInfo{seen})
	if ggui.Peek(m.Unread)["b"] {
		t.Fatal("seen elsewhere, still unread here")
	}
	// A window opened after sees what the daemon says is unread.
	fresh := newModel(config.Default(), "")
	fresh.noteStatus([]*protocol.SessionInfo{next})
	if !ggui.Peek(fresh.Unread)["b"] {
		t.Fatal("a new window lost what is unread")
	}
}

func TestCompletedSessionIgnoresOldTerminalProgress(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	s := &protocol.SessionInfo{Id: "s", State: protocol.StateRunning, Status: protocol.AgentDone, Busy: true}
	m.Sessions.Set([]*protocol.SessionInfo{s})
	if m.dotOf(s) != dotRest {
		t.Fatal("a completed session stayed active because of old terminal progress")
	}
	s.Status = protocol.AgentWorking
	m.Unread.Set(map[string]bool{"s": true})
	if m.dotOf(s) != dotWorking {
		t.Fatal("an old completion mark hid the session's new work")
	}
}

func TestSidebarLabels(t *testing.T) {
	sessions := []*protocol.SessionInfo{
		{Id: "1", Agent: "claude", Project: "/w/api", Branch: "feat/login"},
		{Id: "2", Agent: "shell", Project: "/oss/api"},
		{Id: "3", Agent: "codex", Project: "/w/web"},
	}
	groups := groupSessions(sessions, nil, nil)
	labels := projectLabels(groups, nil)
	var names []string
	for _, g := range groups {
		names = append(names, labels[g.Key])
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"", "oss/api", "w/api"}) {
		t.Fatalf("labels %q", names)
	}
	// The same folder on two hosts goes by its host.
	twin := groupSessions([]*protocol.SessionInfo{{Id: "1", NodeId: "a", Project: "/w/api"}, {Id: "2", NodeId: "b", Project: "/w/api"}}, []*protocol.Node{{Id: "a", Name: "mac"}, {Id: "b", Name: "box"}}, nil)
	labels = projectLabels(twin, []*protocol.Node{{Id: "a", Name: "mac"}, {Id: "b", Name: "box"}})
	if labels[twin[0].Key] != "api · mac" && labels[twin[0].Key] != "api · box" || labels[twin[0].Key] == labels[twin[1].Key] {
		t.Fatalf("twin labels %v", labels)
	}
}

func TestRankFilesPrefersNamesAndRuns(t *testing.T) {
	paths := []string{"internal/gui/view.go", "internal/gui/viewer_test.go", "docs/overview.md", "cmd/mako/main.go", "vendor/x/very/long/path/view.go"}
	ranked := func(q string) []string {
		var out []string
		for _, f := range rankFiles(paths, q, 10) {
			out = append(out, f.Path)
		}
		return out
	}
	got := ranked("view")
	if len(got) != 4 || got[0] != "internal/gui/view.go" {
		t.Fatalf("ranked %q", got)
	}
	if got := ranked("makomain"); len(got) != 1 || got[0] != "cmd/mako/main.go" {
		t.Fatalf("ranked %q", got)
	}
	if got := ranked("zzz"); len(got) != 0 {
		t.Fatalf("ranked %q", got)
	}
}

// The sidebar's width and the height of its projects stay in bounds,
// however the settings file has them.
func TestSidebarSizesStayInBounds(t *testing.T) {
	p := prefs{SidebarWidth: 5000, SidebarSplit: 2}.normalized()
	if p.SidebarWidth != maxSidebarWidth || p.SidebarSplit != minSidebarSplit {
		t.Fatalf("sidebar width %v, split %v", p.SidebarWidth, p.SidebarSplit)
	}
	if p := (prefs{AgentGroup: "nope", AgentSort: "nope", AgentFilter: "nope"}).normalized(); p.AgentGroup != agentGroupFolder || p.AgentSort != agentSortRecent || p.AgentFilter != "" {
		t.Fatalf("agent view %q %q %q", p.AgentGroup, p.AgentSort, p.AgentFilter)
	}
}

// A notification a program posts itself marks its session unread, unless
// mako follows the agent's hooks and says so itself; a bell does not.
func TestAProgramsOwnNotificationIsUnread(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.Prefs.Update(func(p prefs) prefs { p.Notify = false; return p })
	shell := &protocol.SessionInfo{Id: "sh", State: protocol.StateRunning}
	agent := &protocol.SessionInfo{Id: "ag", State: protocol.StateRunning, Caps: protocol.CapHooks}
	rang := &protocol.SessionInfo{Id: "bell", State: protocol.StateRunning}
	m.Sessions.Set([]*protocol.SessionInfo{shell, agent, rang})

	notice := &protocol.Notice{Title: "Build", Body: "done", Seq: 1}
	shell, agent, rang = proto.CloneOf(shell), proto.CloneOf(agent), proto.CloneOf(rang)
	shell.Notice, agent.Notice, rang.Bells = notice, notice, 1
	next := []*protocol.SessionInfo{shell, agent, rang}
	m.noteStatus(next)
	m.Sessions.Set(next)
	if u := ggui.Peek(m.Unread); !u["sh"] || u["ag"] || u["bell"] {
		t.Fatalf("unread %v", u)
	}
	// The same notification polled again is not new.
	m.Unread.Set(nil)
	m.noteStatus(next)
	if u := ggui.Peek(m.Unread); len(u) != 0 {
		t.Fatalf("unread %v", u)
	}
}

// A session out of view tells the desktop, one notification for each
// session, and a click on it opens the session.
func TestNotificationsOpenTheirSession(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Box() }, ggui.Sz(200, 100))
	defer m.shutdown()
	defer p.Close()
	p.Setup(func() { setup(m) })
	p.Frame()
	s := &protocol.SessionInfo{Id: "s", State: protocol.StateRunning, Status: protocol.AgentDone}
	m.announce(s)
	m.announce(s)
	shown := p.Notifications()
	if len(shown) != 1 || shown[0].ID != sessionTarget("s") || shown[0].Body == "" {
		t.Fatalf("notifications %+v", shown)
	}
	p.ClickNotification(sessionTarget("s"), "")
	if ggui.Peek(m.Page) != "workspace" || ggui.Peek(m.Selected) != "s" {
		t.Fatalf("a click opened %q, %q", ggui.Peek(m.Page), ggui.Peek(m.Selected))
	}
}

func TestFreshWindowSurfacesBackgroundAutoFixNoticeInInboxAndToast(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.Prefs.Update(func(p prefs) prefs { p.Notify = false; return p })

	// Simulate a session that received a background Auto-fix notice while no window was open.
	s := &protocol.SessionInfo{
		Id:           "bg-fix-1",
		Name:         "Auto-fix PR #41",
		Agent:        "claude",
		Project:      "/tmp/repo",
		State:        protocol.StateRunning,
		Status:       protocol.AgentWorking,
		StateSeq:     2,
		AttentionSeq: 2,
		SeenSeq:      0,
		Notice: &protocol.Notice{
			Title: "Auto-fix",
			Body:  "PR #41: CI / unit",
			Seq:   1,
		},
	}
	m.noteStatus([]*protocol.SessionInfo{s})
	m.Sessions.Set([]*protocol.SessionInfo{s})
	if !ggui.Peek(m.Unread)["bg-fix-1"] {
		t.Fatal("background Auto-fix session was not marked unread on fresh window open")
	}
	items := collectInboxItems(ggui.Peek(m.Sessions), ggui.Peek(m.Unread))
	if len(items) != 1 || items[0].Session.GetId() != "bg-fix-1" || items[0].Kind != inboxUnread {
		t.Fatalf("Needs You items = %+v; want 1 unread item for bg-fix-1", items)
	}
}
