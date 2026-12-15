package gui

import (
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestProjectAgentsPanelFiltersMessagesAndOpensSessions(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	old := i18n.Current()
	i18n.Set("en")
	t.Cleanup(func() { i18n.Set(old) })
	m := newModel(config.Default(), "")
	root := fileRoot{Node: "node", Path: t.TempDir()}
	snapshot := projectAgentsPreviewData(root)
	signal.Set(m.sessions.ProjectAgents, projectAgentsView{Root: root, Data: snapshot, Loaded: true, Updated: time.Now()})
	for _, a := range snapshot.GetAgents() {
		m.sessions.dialing[a.GetSession().GetId()] = true
	}
	p := ggui.ProbeBuilder(func() ggui.Widget { return projectAgentsBody(m, root) }, ggui.Sz(360, 1000))
	defer p.Close()
	p.Frame()
	for _, text := range []string{"1 working", "1 waiting", "1 unread", "Review cancellation", "Build passed", "Not yet received"} {
		if _, ok := p.Semantics().Find(ggui.RoleText, text); !ok {
			t.Fatalf("missing %q:\n%s", text, p.Semantics().String())
		}
	}
	// An acknowledged message is the usual case and says nothing of it.
	if _, ok := p.Semantics().Find(ggui.RoleText, "Acknowledged"); ok {
		t.Fatal("an acknowledged message was labelled")
	}
	if _, ok := p.Find("Messages divider"); !ok {
		t.Fatal("the agents and their messages cannot be resized")
	}
	p.Tap("Filter messages for Reviewer")
	if _, ok := p.Semantics().Find(ggui.RoleText, "Build passed"); ok {
		t.Fatal("another agent's message was shown after filtering")
	}
	if _, ok := p.Semantics().Find(ggui.RoleText, "Review cancellation"); !ok {
		t.Fatal("filtered message disappeared")
	}
	p.Tap("All agents")
	if _, ok := p.Semantics().Find(ggui.RoleText, "Build passed"); !ok {
		t.Fatal("clearing the filter did not restore messages")
	}
	p.Tap("Open session Reviewer")
	if m.layout.peekActiveTab() != "reviewer" {
		t.Fatal("opening the session did not select it")
	}
	if _, ok := m.session("reviewer"); !ok {
		t.Fatal("a newly spawned session was not added before opening")
	}
}

func TestProjectAgentHierarchyHandlesMissingParentsAndCycles(t *testing.T) {
	makeAgent := func(id, parent string) *protocol.ProjectAgent {
		return &protocol.ProjectAgent{Session: &protocol.SessionInfo{Id: id}, ParentSessionId: parent}
	}
	rows := projectAgentRows([]*protocol.ProjectAgent{makeAgent("child", "parent"), makeAgent("parent", ""), makeAgent("orphan", "missing"), makeAgent("a", "b"), makeAgent("b", "a")})
	var ids []string
	for _, row := range rows {
		ids = append(ids, row.Agent.GetSession().GetId())
	}
	if !slices.Equal(ids, []string{"parent", "child", "orphan", "a", "b"}) || rows[1].Depth != 1 {
		t.Fatalf("hierarchy: %v", rows)
	}
}

func TestProjectAgentMonitorPollsOnlyWhileShownAndChangesProjects(t *testing.T) {
	m, p := daemonApp(t)
	m.launch("sleeper", "", t.TempDir())
	probeUntil(t, p, "first session", func() bool { return len(signal.Peek(m.sessions.Sessions)) == 1 })
	first := m.layout.peekActiveTab()
	signal.Set(m.chrome.DetailTab, agentsTab)
	probeUntil(t, p, "agent monitor", func() bool { return signal.Peek(m.sessions.ProjectAgents).Loaded })
	v := signal.Peek(m.sessions.ProjectAgents)
	if v.Err != "" || len(v.Data.GetAgents()) != 1 {
		t.Fatalf("monitor: %+v", v)
	}
	signal.Set(m.chrome.DetailsOpen, false)
	p.Frame()
	before := m.sessions.projectAgentsGen
	deadline := time.Now().Add(2200 * time.Millisecond)
	for time.Now().Before(deadline) {
		p.Frame()
		time.Sleep(20 * time.Millisecond)
	}
	if m.sessions.projectAgentsGen != before {
		t.Fatal("hidden monitor kept polling")
	}
	m.launch("sleeper", "", t.TempDir())
	probeUntil(t, p, "second session", func() bool { return len(signal.Peek(m.sessions.Sessions)) == 2 && m.layout.peekActiveTab() != first })
	signal.Set(m.chrome.DetailsOpen, true)
	probeUntil(t, p, "second project monitor", func() bool {
		v := signal.Peek(m.sessions.ProjectAgents)
		return v.Loaded && v.Root == m.filesRoot() && len(v.Data.GetAgents()) == 1 && v.Data.GetAgents()[0].GetSession().GetId() != first
	})
}

func TestProjectAgentMonitorExplainsOlderDaemons(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "n", Revision: protocol.RevisionProjectAgents - 1}})
	m.sessions.projectAgentsBusy = true
	m.sessions.projectAgentsBusyRoot = fileRoot{Node: "n", Path: "/other"}
	root := fileRoot{Node: "n", Path: "/project"}
	m.loadProjectAgents(root)
	if v := signal.Peek(m.sessions.ProjectAgents); v.Err == "" || v.Loading || !v.Loaded {
		t.Fatalf("old daemon was not explained: %+v", v)
	}
	if m.sessions.projectAgentsBusy || m.sessions.projectAgentsBusyRoot != (fileRoot{}) {
		t.Fatalf("old daemon did not clear busy state: busy=%v root=%+v", m.sessions.projectAgentsBusy, m.sessions.projectAgentsBusyRoot)
	}
	gen := m.sessions.projectAgentsGen
	if gen != 1 {
		t.Fatalf("projectAgentsGen after old daemon error = %d, want 1", gen)
	}
	// Repeating for the same old-daemon root must not bump projectAgentsGen.
	m.loadProjectAgents(root)
	if m.sessions.projectAgentsGen != gen {
		t.Fatalf("repeated old-daemon loadProjectAgents bumped projectAgentsGen from %d to %d", gen, m.sessions.projectAgentsGen)
	}
}

func TestLoadProjectAgentsNilPostDoesNotMutateState(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "n", Revision: protocol.RevisionProjectAgents}})
	m.loadProjectAgents(fileRoot{Node: "n", Path: "/project"})
	if m.sessions.projectAgentsGen != 0 {
		t.Fatalf("projectAgentsGen with nil post = %d, want 0", m.sessions.projectAgentsGen)
	}
	if m.sessions.projectAgentsBusy || m.sessions.projectAgentsBusyRoot != (fileRoot{}) {
		t.Fatalf("busy state mutated with nil post: busy=%v root=%+v", m.sessions.projectAgentsBusy, m.sessions.projectAgentsBusyRoot)
	}
	if v := signal.Peek(m.sessions.ProjectAgents); v != (projectAgentsView{}) {
		t.Fatalf("ProjectAgents mutated with nil post: %+v", v)
	}
}

func TestProjectMessagePreviewPreservesUnicode(t *testing.T) {
	text := strings.Repeat("메시지", 100) + "\ncontinued"
	if got := projectMessagePreview(text); len([]rune(got)) != 181 || !strings.HasSuffix(got, "…") {
		t.Fatalf("preview: %q", got)
	}
}

func TestLoadProjectAgentsDeduplicatesUnchangedBackgroundRefreshes(t *testing.T) {
	m, p := daemonApp(t)
	signal.Set(m.chrome.DetailsOpen, false)
	p.Frame()

	proj := t.TempDir()
	c, err := m.link.client(t.Context())
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	if _, err := c.Open(t.Context(), &protocol.OpenSession{Agent: "sleeper", Project: proj, Cols: 80, Rows: 24}); err != nil {
		t.Fatalf("Open first sleeper: %v", err)
	}
	root := fileRoot{Node: signal.Peek(m.sessions.Conn).Self.GetId(), Path: proj}

	// Initial load flips Loading=true and populates Data + Updated.
	m.loadProjectAgents(root)
	if !signal.Peek(m.sessions.ProjectAgents).Loading {
		t.Fatal("initial loadProjectAgents did not mark Loading=true")
	}
	probeUntil(t, p, "initial project agents load", func() bool {
		return signal.Peek(m.sessions.ProjectAgents).Loaded && !m.sessions.projectAgentsBusy
	})
	first := signal.Peek(m.sessions.ProjectAgents)
	if first.Err != "" || first.Loading || first.Updated.IsZero() || len(first.Data.GetAgents()) != 1 {
		t.Fatalf("initial ProjectAgents = %+v", first)
	}

	// Watch reactive invalidations of m.ProjectAgents.
	var watchFires atomic.Int32
	watchP := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Reactive(func() ggui.Widget {
			_ = signal.Get(m.sessions.ProjectAgents)
			watchFires.Add(1)
			return widget.EmptyBox()
		})
	}, ggui.Sz(100, 100))
	defer watchP.Close()
	watchP.Frame()
	watchFires.Store(0)

	// Background refresh with an equal snapshot must NOT flip Loading=true,
	// must deduplicate overlapping calls, and must produce 0 reactive writes.
	m.loadProjectAgents(root)
	if !m.sessions.projectAgentsBusy {
		t.Fatal("background loadProjectAgents did not set projectAgentsBusy")
	}
	if signal.Peek(m.sessions.ProjectAgents).Loading {
		t.Fatal("background loadProjectAgents flipped Loading=true on already-loaded root")
	}
	gen := m.sessions.projectAgentsGen
	m.loadProjectAgents(root)
	if m.sessions.projectAgentsGen != gen {
		t.Fatal("overlapping loadProjectAgents for same root was not deduplicated")
	}
	probeUntil(t, p, "background refresh finished", func() bool { return !m.sessions.projectAgentsBusy })
	watchP.Frame()

	second := signal.Peek(m.sessions.ProjectAgents)
	if got := watchFires.Load(); got != 0 {
		t.Fatalf("reactive watcher fired %d times on unchanged background refresh, want 0\nfirst:  %v\nsecond: %v", got, first.Data, second.Data)
	}
	if second.Data != first.Data {
		t.Fatal("unchanged background refresh replaced Data pointer")
	}
	if !second.Updated.Equal(first.Updated) {
		t.Fatalf("unchanged background refresh moved Updated from %v to %v", first.Updated, second.Updated)
	}

	// Opening another agent in the same project changes the snapshot and
	// must publish once to reactive watchers.
	if _, err := c.Open(t.Context(), &protocol.OpenSession{Agent: "sleeper", Project: proj, Cols: 80, Rows: 24}); err != nil {
		t.Fatalf("Open second sleeper: %v", err)
	}
	m.loadProjectAgents(root)
	probeUntil(t, p, "changed refresh finished", func() bool { return !m.sessions.projectAgentsBusy })
	watchP.Frame()

	if got := watchFires.Load(); got != 1 {
		t.Fatalf("reactive watcher fired %d times on changed refresh, want 1", got)
	}
	third := signal.Peek(m.sessions.ProjectAgents)
	if len(third.Data.GetAgents()) != 2 || third.Data == first.Data {
		t.Fatalf("changed refresh did not update Data: %+v", third)
	}
}
