package gui

import (
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestStatusOutOfViewIsUnread(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Update(m.Prefs, func(p prefs) prefs { p.Notify = false; return p })
	at := time.Now()
	shown := &protocol.SessionInfo{Id: "a", State: protocol.StateRunning, Status: protocol.AgentWorking, StatusAt: timestamppb.New(at)}
	hidden := &protocol.SessionInfo{Id: "b", State: protocol.StateRunning, Status: protocol.AgentWorking, StatusAt: timestamppb.New(at)}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{shown, hidden})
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
	signal.Set(m.sessions.Sessions, next)
	if u := signal.Peek(m.sessions.Unread); u["a"] || !u["b"] {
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
	if signal.Peek(m.sessions.Unread)["b"] {
		t.Fatal("seen session still unread")
	}
	// A session gone takes its mark with it.
	signal.Set(m.sessions.Unread, map[string]bool{"gone": true})
	m.noteStatus(next)
	if len(signal.Peek(m.sessions.Unread)) != 0 {
		t.Fatalf("unread %v", signal.Peek(m.sessions.Unread))
	}
}

// A session whose daemon numbers its status is unread as that daemon
// says, whatever this window saw of it between its polls; looked at in
// another window, it is read here too.
func TestNumberedAttentionIsTheDaemons(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Update(m.Prefs, func(p prefs) prefs { p.Notify = false; return p })
	started := timestamppb.Now()
	s := &protocol.SessionInfo{Id: "b", State: protocol.StateRunning, Status: protocol.AgentWorking, StartedAt: started, StateSeq: 1}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s})
	// Done and at work again between two polls: the work is all the poll
	// shows, and the turn done unread all the same.
	next := proto.CloneOf(s)
	next.StateSeq, next.AttentionSeq = 3, 2
	m.noteStatus([]*protocol.SessionInfo{next})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{next})
	if !signal.Peek(m.sessions.Unread)["b"] {
		t.Fatal("a turn done between polls was missed")
	}
	// Seen in another window.
	seen := proto.CloneOf(next)
	seen.SeenSeq = 2
	m.noteStatus([]*protocol.SessionInfo{seen})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{seen})
	if signal.Peek(m.sessions.Unread)["b"] {
		t.Fatal("seen elsewhere, still unread here")
	}
	// A window opened after sees what the daemon says is unread.
	fresh := newModel(config.Default(), "")
	fresh.noteStatus([]*protocol.SessionInfo{next})
	if !signal.Peek(fresh.sessions.Unread)["b"] {
		t.Fatal("a new window lost what is unread")
	}
}

func TestCompletedSessionIgnoresOldTerminalProgress(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	s := &protocol.SessionInfo{Id: "s", State: protocol.StateRunning, Status: protocol.AgentDone, Busy: true}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s})
	if m.dotOf(s) != dotRest {
		t.Fatal("a completed session stayed active because of old terminal progress")
	}
	s.Status = protocol.AgentWorking
	signal.Set(m.sessions.Unread, map[string]bool{"s": true})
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
	for kept, want := range map[float64]float64{0: sidebarMenu, 2: minSidebarMenu, 5000: maxSidebarMenu} {
		if p := (prefs{SidebarMenu: kept}).normalized(); p.SidebarMenu != want {
			t.Fatalf("sidebar menu kept as %v is %v, want %v", kept, p.SidebarMenu, want)
		}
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
	signal.Update(m.Prefs, func(p prefs) prefs { p.Notify = false; return p })
	shell := &protocol.SessionInfo{Id: "sh", State: protocol.StateRunning}
	agent := &protocol.SessionInfo{Id: "ag", State: protocol.StateRunning, Caps: protocol.CapHooks}
	rang := &protocol.SessionInfo{Id: "bell", State: protocol.StateRunning}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{shell, agent, rang})

	notice := &protocol.Notice{Title: "Build", Body: "done", Seq: 1}
	shell, agent, rang = proto.CloneOf(shell), proto.CloneOf(agent), proto.CloneOf(rang)
	shell.Notice, agent.Notice, rang.Bells = notice, notice, 1
	next := []*protocol.SessionInfo{shell, agent, rang}
	m.noteStatus(next)
	signal.Set(m.sessions.Sessions, next)
	if u := signal.Peek(m.sessions.Unread); !u["sh"] || u["ag"] || u["bell"] {
		t.Fatalf("unread %v", u)
	}
	// The same notification polled again is not new.
	signal.Set(m.sessions.Unread, nil)
	m.noteStatus(next)
	if u := signal.Peek(m.sessions.Unread); len(u) != 0 {
		t.Fatalf("unread %v", u)
	}
}

// A session out of view tells the desktop, one notification for each
// session, and a click on it opens the session.
func TestNotificationsOpenTheirSession(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.EmptyBox() }, ggui.Sz(200, 100))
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
	if signal.Peek(m.settings.Page) != "workspace" || m.layout.peekActiveTab() != "s" {
		t.Fatalf("a click opened %q, %q", signal.Peek(m.settings.Page), m.layout.peekActiveTab())
	}
}

func TestFreshWindowSurfacesBackgroundAutoFixNoticeInInboxAndToast(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Update(m.Prefs, func(p prefs) prefs { p.Notify = false; return p })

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
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s})
	if !signal.Peek(m.sessions.Unread)["bg-fix-1"] {
		t.Fatal("background Auto-fix session was not marked unread on fresh window open")
	}
	items := collectInboxItems(signal.Peek(m.sessions.Sessions), signal.Peek(m.sessions.Unread))
	if len(items) != 1 || items[0].Session.GetId() != "bg-fix-1" || items[0].Kind != inboxUnread {
		t.Fatalf("Needs You items = %+v; want 1 unread item for bg-fix-1", items)
	}
}

func TestAnnounceUsesNoticeOnAgentDoneAndToastedNoticesResetAndPrune(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.EmptyBox() }, ggui.Sz(200, 100))
	defer m.shutdown()
	defer p.Close()
	p.Setup(func() { setup(m) })
	p.Frame()

	// 1. announce() must surface Notice.Body even when Status == AgentDone
	// (an idle session that just received a background plugin dispatch).
	s := &protocol.SessionInfo{
		Id:      "idle-done",
		Project: "/tmp/repo",
		State:   protocol.StateRunning,
		Status:  protocol.AgentDone,
		Notice:  &protocol.Notice{Title: "mako-git", Body: "PR #43: CI / unit", Seq: 1},
	}
	m.announce(s)
	shown := p.Notifications()
	if len(shown) != 1 || shown[0].Body != "repo · PR #43: CI / unit" {
		t.Fatalf("announce on AgentDone with notice = %+v, want body with notice text", shown)
	}

	// Once notice is cleared, a subsequent AgentDone announces "Finished its turn".
	s2 := &protocol.SessionInfo{
		Id:      "idle-done-2",
		Project: "/tmp/repo",
		State:   protocol.StateRunning,
		Status:  protocol.AgentDone,
	}
	m.announce(s2)
	shown = p.Notifications()
	if len(shown) != 2 || shown[1].Body != "repo · Finished its turn" {
		t.Fatalf("announce on AgentDone without notice = %+v", shown)
	}

	// 2. toastedNotices must reset when StartedAt changes (after session restart)
	// and be pruned when a session exits or disappears.
	t1 := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Minute)
	run1 := &protocol.SessionInfo{
		Id:           "restart-me",
		State:        protocol.StateRunning,
		Status:       protocol.AgentDone,
		StartedAt:    timestamppb.New(t1),
		StateSeq:     2,
		AttentionSeq: 2,
		SeenSeq:      1,
		Notice:       &protocol.Notice{Title: "mako-git", Body: "first run", Seq: 1},
	}
	m.noteStatus([]*protocol.SessionInfo{run1})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{run1})
	got, ok := m.sessions.toastedNotices["restart-me"]
	if !ok || !got.startedAt.Equal(t1) || got.seq != 1 {
		t.Fatalf("toastedNotices after run1 = %+v (ok=%v)", got, ok)
	}

	// Restarting the session gives a new StartedAt and resets Notice.Seq to 1;
	// toastSessionNotice must accept seq 1 for the new StartedAt.
	run2 := proto.CloneOf(run1)
	run2.StartedAt = timestamppb.New(t2)
	run2.StateSeq = 1
	run2.AttentionSeq = 1
	run2.SeenSeq = 0
	run2.Notice = &protocol.Notice{Title: "mako-git", Body: "second run", Seq: 1}
	m.noteStatus([]*protocol.SessionInfo{run2})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{run2})
	got, ok = m.sessions.toastedNotices["restart-me"]
	if !ok || !got.startedAt.Equal(t2) || got.seq != 1 {
		t.Fatalf("toastedNotices did not update on StartedAt change: %+v (ok=%v)", got, ok)
	}

	// Exiting or disappearing prunes m.toastedNotices.
	exited := proto.CloneOf(run2)
	exited.State = protocol.StateExited
	m.noteStatus([]*protocol.SessionInfo{exited})
	if _, ok := m.sessions.toastedNotices["restart-me"]; ok {
		t.Fatal("exited session was not pruned from toastedNotices")
	}
}

func TestAttentionBadgeHookAndFallbackSafety(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	// Calling setBadge without app or hook must be a safe no-op.
	m.setBadge("1")

	var got []string
	m.setBadgeHook = func(label string) { got = append(got, label) }

	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.EmptyBox() }, ggui.Sz(200, 100))
	defer m.shutdown()
	defer p.Close()
	p.Setup(func() { setup(m) })
	p.Frame()

	s := &protocol.SessionInfo{Id: "s-attn", State: protocol.StateRunning, Status: protocol.AgentError}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s})
	p.Frame()
	if len(got) == 0 || got[len(got)-1] != "1" {
		t.Fatalf("badge hook = %v, want last \"1\"", got)
	}

	signal.Set(m.sessions.Sessions, nil)
	p.Frame()
	if got[len(got)-1] != "" {
		t.Fatalf("badge hook after clear = %v, want last \"\"", got)
	}
}
