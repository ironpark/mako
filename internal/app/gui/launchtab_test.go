package gui

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// Each New session opens a tab of its own, with what it picks of its own,
// and a tab closed forgets its own alone.
func TestEachNewSessionOpensItsOwnTab(t *testing.T) {
	m := newModel(config.Default(), "")
	a := m.openNew("n", "/work/a")
	b := m.openNew("n", "/work/b")
	tabs := slices.DeleteFunc(slices.Clone(m.layout.peekTabs()), func(id string) bool { return !isLaunchTab(id) })
	if len(tabs) != 2 || a == b {
		t.Fatalf("new sessions' tabs = %q", tabs)
	}
	if m.launchShown() != b {
		t.Fatal("the tab opened last is not the one shown")
	}
	signal.Update(a.Form, func(f newSession) newSession { f.Prompt = "first"; return f })
	if signal.Peek(b.Form).Prompt != "" || signal.Peek(b.Form).Project != "/work/b" {
		t.Fatalf("the second tab took the first's: %+v", signal.Peek(b.Form))
	}
	m.closeLaunch(tabs[1])
	if m.sessions.launches[tabs[1]] != nil || m.sessions.launches[tabs[0]] != a || signal.Peek(a.Form).Prompt != "first" {
		t.Fatal("closing one new session's tab lost the other's")
	}
}

// Creating a new session from a pane tab bar or project scope prefers this
// machine's clone when available, falls back to the remote node when the
// project exists only there, and still honors explicit remote openNew calls.
func TestNewSessionPrefersLocalWhenAvailable(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	self := &protocol.Node{Id: "studio", Name: "MacStudio", Os: "darwin", Source: "self"}
	box := &protocol.Node{Id: "box", Name: "build-box", Os: "linux", Source: "mesh"}
	signal.Set(m.sessions.Conn, connState{OK: true, Self: self})
	signal.Set(m.sessions.Nodes, []*protocol.Node{self, box})

	// Defined project: root 0 exists on both box and studio; root 1 only on box.
	// A second multi-root project has root 0 only on box and root 1 on studio.
	signal.Set(m.Spaces, spaceList{
		Projects: []project{
			{
				ID:   "p-both",
				Name: "Both",
				Roots: []projectRoot{
					{
						Remote: "github.com/acme/shared",
						Locations: []fileRoot{
							{Node: "box", Path: "/srv/shared"},
							{Node: "studio", Path: "/w/shared"},
						},
					},
					{
						Remote:    "github.com/acme/linux-only",
						Locations: []fileRoot{{Node: "box", Path: "/srv/linux-only"}},
					},
				},
			},
			{
				ID:   "p-second-local",
				Name: "SecondLocal",
				Roots: []projectRoot{
					{Remote: "github.com/acme/remote-first", Locations: []fileRoot{{Node: "box", Path: "/srv/remote-first"}}},
					{Remote: "github.com/acme/local-second", Locations: []fileRoot{{Node: "studio", Path: "/w/local-second"}}},
				},
			},
		},
	})
	signal.Update(m.Prefs, func(p prefs) prefs {
		p.Projects = []keptProject{
			{Node: "studio", Path: "/w/auto-repo", Remote: "github.com/acme/auto"},
		}
		return p
	})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s-shared-box", NodeId: "box", Project: "/srv/shared/cmd", Repo: "/srv/shared", Remote: "github.com/acme/shared"},
		{Id: "s-linux-only", NodeId: "box", Project: "/srv/linux-only", Repo: "/srv/linux-only", Remote: "github.com/acme/linux-only"},
		{Id: "s-auto-box", NodeId: "box", Project: "/srv/auto-repo", Repo: "/srv/auto-repo", Remote: "github.com/acme/auto"},
	})

	clickPanePlus := func(activeTab string) newSession {
		t.Helper()
		m.editLayout(func(root *layoutNode) int {
			g := root.groups()[0]
			g.Tabs = []string{activeTab}
			g.Active = activeTab
			return g.ID
		})
		m.clearTabEases()
		group := ggui.Derived(func(read ggui.Read) tabGroup { return *read.Get(m.layout.Layout).groups()[0] })
		p := ggui.ProbeBuilder(func() ggui.Widget { return paneTabBar(m, 1, group) }, ggui.Sz(800, 48))
		defer p.Close()
		p.Frame()
		plus, ok := p.Semantics().Find(ggui.RoleButton, T("New session…"))
		if !ok {
			t.Fatalf("missing pane + button:\n%s", p.Semantics().String())
		}
		p.Click(plus.Rect.Origin.Add(ggui.Pt(plus.Rect.Size.W/2, plus.Rect.Size.H/2)))
		p.Frame()
		tab := m.layout.peekActiveTab()
		if !isLaunchTab(tab) || m.sessions.launches[tab] == nil {
			t.Fatalf("expected launch tab, got %q", tab)
		}
		return signal.Peek(m.sessions.launches[tab].Form)
	}

	// 1) Active remote session in a defined project root that also exists locally -> studio.
	if got := clickPanePlus("s-shared-box"); got.NodeID != "studio" || got.Project != "/w/shared" {
		t.Fatalf("shared defined root: got (%q, %q), want (\"studio\", \"/w/shared\")", got.NodeID, got.Project)
	}

	// 2) Active remote session in an auto-grouped repo that has a local kept clone -> studio.
	if got := clickPanePlus("s-auto-box"); got.NodeID != "studio" || got.Project != "/w/auto-repo" {
		t.Fatalf("auto-grouped repo: got (%q, %q), want (\"studio\", \"/w/auto-repo\")", got.NodeID, got.Project)
	}

	// 3) Active remote doc tab in a shared repo -> studio.
	docID := docTabID("box", "/srv/shared/main.go")
	signal.Set(m.layout.Docs, map[string]docInfo{
		docID: {Node: "box", Path: "/srv/shared/main.go", Root: fileRoot{Node: "box", Path: "/srv/shared"}},
	})
	if got := clickPanePlus(docID); got.NodeID != "studio" || got.Project != "/w/shared" {
		t.Fatalf("remote doc tab: got (%q, %q), want (\"studio\", \"/w/shared\")", got.NodeID, got.Project)
	}

	// 4) Active remote-only session with no local clone -> stays on box.
	if got := clickPanePlus("s-linux-only"); got.NodeID != "box" || got.Project != "/srv/linux-only" {
		t.Fatalf("remote-only session: got (%q, %q), want (\"box\", \"/srv/linux-only\")", got.NodeID, got.Project)
	}

	// 5) Multi-root project whose first root is remote-only and second root is local -> scope picks local.
	m.setScope(scopeKey{Section: "p-second-local"})
	l := m.openNew("", "")
	if got := signal.Peek(l.Form); got.NodeID != "studio" || got.Project != "/w/local-second" {
		t.Fatalf("project scope with second local root: got (%q, %q), want (\"studio\", \"/w/local-second\")", got.NodeID, got.Project)
	}

	// 6) Explicit remote openNew (e.g. "New session on build-box") is preserved.
	explicit := m.openNew("box", "/srv/shared")
	if got := signal.Peek(explicit.Form); got.NodeID != "box" || got.Project != "/srv/shared" {
		t.Fatalf("explicit remote openNew: got (%q, %q), want (\"box\", \"/srv/shared\")", got.NodeID, got.Project)
	}
}

func TestNewSessionExcludesShellOption(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	got := sessionAgentTargets([]string{"shell", "shell:login", "claude", "claude:opus", "codex"})
	want := []string{"claude", "claude:opus", "codex"}
	if !slices.Equal(got, want) {
		t.Fatalf("sessionAgentTargets = %v, want %v", got, want)
	}

	m := newModel(config.Default(), "")
	self := &protocol.Node{
		Id: "studio", Name: "MacStudio", Source: "self",
		Agents: []*protocol.AgentInfo{
			{Name: "shell"},
			{Name: "claude", Profiles: []string{"opus"}},
			{Name: "codex"},
		},
	}
	signal.Set(m.sessions.Conn, connState{OK: true, Self: self})
	signal.Set(m.sessions.Nodes, []*protocol.Node{self})
	signal.Set(m.sessions.Agents, []string{"shell", "claude", "claude:opus", "codex"})

	// Even if prefs or lastAgent held "shell", openNew chooses a non-shell agent.
	m.sessions.lastAgent = "shell"
	signal.Update(m.Prefs, func(p prefs) prefs { p.DefaultAgent = "shell"; return p })
	l := m.openNew("studio", "/work/a")
	if agent := signal.Peek(l.Form).Agent; agent == "shell" || agent == "" {
		t.Fatalf("openNew picked %q when shell was default/lastAgent", agent)
	}

	// The new-session tab's Agent selector omits shell while keeping AI agents.
	tabID := m.layout.peekActiveTab()
	p := ggui.ProbeBuilder(func() ggui.Widget { return launchBox(m, tabID, l) }, ggui.Sz(720, 320))
	defer p.Close()
	p.Frame()
	sel, ok := p.Semantics().Find(ggui.RoleSelect, T("Agent"))
	if !ok {
		t.Fatalf("missing Agent selector:\n%s", p.Semantics().String())
	}
	p.Click(sel.Rect.Origin.Add(ggui.Pt(sel.Rect.Size.W/2, sel.Rect.Size.H/2)))
	p.Frame()
	p.Frame()
	if _, hasShell := p.Semantics().Find(ggui.RoleOption, "shell"); hasShell {
		t.Fatalf("new-session Agent selector unexpectedly offered shell:\n%s", p.Semantics().String())
	}
	if _, hasClaude := p.Semantics().Find(ggui.RoleOption, "claude"); !hasClaude {
		t.Fatalf("new-session Agent selector missing claude:\n%s", p.Semantics().String())
	}
	if _, hasCodex := p.Semantics().Find(ggui.RoleOption, "codex"); !hasCodex {
		t.Fatalf("new-session Agent selector missing codex:\n%s", p.Semantics().String())
	}
}

func TestLaunchCapsAndEffortFiltering(t *testing.T) {
	self := &protocol.Node{
		Id:       "studio",
		Name:     "MacStudio",
		Source:   "self",
		Revision: protocol.Revision,
		Agents: []*protocol.AgentInfo{
			{Name: "shell"},
			{
				Name:     "claude",
				Profiles: []string{"fast"},
				ProfileDetails: []*protocol.AgentProfileInfo{
					{Name: "fast", Model: "claude-sonnet-4-6", Effort: "low", Yolo: true},
				},
			},
			{Name: "codex"},
			{Name: "opencode"},
			{Name: "omp", Caps: protocol.CapOMPRPC},
			{Name: "customacp", Caps: protocol.CapACP},
		},
	}
	conn := connState{OK: true, Self: self}
	nodes := []*protocol.Node{self}
	cfg := config.Default()

	if c := launchCapsFor(conn, nodes, cfg, "studio", "shell"); c.modelMode != "" || c.supportsEffort || c.supportsYolo {
		t.Fatalf("shell caps = %+v, want none", c)
	}
	if c := launchCapsFor(conn, nodes, cfg, "studio", "claude"); c.modelMode != launchModeNative || !c.supportsEffort || !c.supportsYolo {
		t.Fatalf("claude caps = %+v", c)
	}
	// AgentInfo.Model / Effort advertised by the daemon surface as defaults even
	// when local cfg has none (e.g. native settings.json or remote node).
	remote := &protocol.Node{
		Id: "gpu", Revision: protocol.Revision, Trusted: true, TrustsUs: true,
		Agents: []*protocol.AgentInfo{{Name: "claude", Model: "opus", Effort: "high", Yolo: true}},
	}
	if c := launchCapsFor(conn, []*protocol.Node{self, remote}, cfg, "gpu", "claude"); c.defaultModel != "opus" || c.defaultEffort != "high" {
		t.Fatalf("remote claude defaults from AgentInfo = %+v, want opus/high", c)
	}
	if c := launchCapsFor(conn, nodes, cfg, "studio", "claude:fast"); c.defaultModel != "claude-sonnet-4-6" || c.defaultEffort != "low" || !c.defaultYolo {
		t.Fatalf("claude:fast defaults = %+v", c)
	}
	if c := launchCapsFor(conn, nodes, cfg, "studio", "opencode"); c.modelMode != launchModeNative || c.supportsEffort || !c.supportsYolo {
		t.Fatalf("opencode caps = %+v", c)
	}
	if c := launchCapsFor(conn, nodes, cfg, "studio", "omp"); c.modelMode != agentspec.ProtocolOMPRPC || !c.supportsEffort || !c.supportsYolo {
		t.Fatalf("omp rpc caps = %+v", c)
	}
	if c := launchCapsFor(conn, nodes, cfg, "studio", "customacp"); c.modelMode != agentspec.ProtocolACP || c.supportsEffort || !c.supportsYolo {
		t.Fatalf("customacp caps = %+v", c)
	}

	// Older daemon (< RevisionTemplatesAndDecisions) does not advertise overrides.
	old := &protocol.Node{Id: "old", Source: "self", Revision: protocol.RevisionTemplatesAndDecisions - 1, Agents: self.Agents}
	if c := launchCapsFor(connState{OK: true, Self: old}, []*protocol.Node{old}, cfg, "old", "claude"); c.modelMode != "" || c.supportsEffort || c.supportsYolo {
		t.Fatalf("old daemon claude caps = %+v, want none", c)
	}

	catalog := []*protocol.AgentModel{
		{Id: "claude-opus-4-6", Name: "Opus 4.6", Efforts: []string{"low", "medium", "high", "max"}},
		{Id: "claude-haiku-4-5", Name: "Haiku 4.5"}, // fixed effort
	}
	if got := launchEffortChoices(catalog, "claude-opus-4-6", "claude", launchModeNative); !slices.Equal(got, []string{"low", "medium", "high", "max"}) {
		t.Fatalf("opus efforts = %v", got)
	}
	if got := launchEffortChoices(catalog, "claude-haiku-4-5", "claude", launchModeNative); len(got) != 0 {
		t.Fatalf("fixed-effort model efforts = %v, want empty", got)
	}
	if got := launchEffortChoices(catalog, "", "claude", launchModeNative); !slices.Equal(got, []string{"low", "medium", "high", "max"}) {
		t.Fatalf("unset model efforts = %v", got)
	}
}

func TestNewSessionControlsModelEffortYoloNameAndWorktreeBase(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	m := newModel(config.Default(), "")
	self := &protocol.Node{
		Id:       "studio",
		Name:     "MacStudio",
		Source:   "self",
		Revision: protocol.Revision,
		Agents: []*protocol.AgentInfo{
			{
				Name:     "claude",
				Profiles: []string{"yolo"},
				ProfileDetails: []*protocol.AgentProfileInfo{
					{Name: "yolo", Yolo: true},
				},
			},
			{Name: "codex"},
		},
	}
	signal.Set(m.sessions.Conn, connState{OK: true, Self: self})
	signal.Set(m.sessions.Nodes, []*protocol.Node{self})
	signal.Set(m.sessions.Agents, []string{"claude", "claude:yolo", "codex"})
	signal.Set(m.settings.AgentCatalogs, map[string][]*protocol.AgentModel{
		"claude": {
			{Id: "claude-opus-4-6", Name: "Opus 4.6", Efforts: []string{"low", "medium", "high", "max"}},
			{Id: "claude-haiku-4-5", Name: "Haiku 4.5"},
		},
	})

	l := m.openNew("studio", "/work/app")
	signal.Update(l.Form, func(f newSession) newSession { f.Agent = "claude"; return f })
	tabID := m.layout.peekActiveTab()

	p := ggui.ProbeBuilder(func() ggui.Widget { return launchBox(m, tabID, l) }, ggui.Sz(840, 480))
	defer p.Close()
	p.Frame()

	clickNode := func(role ggui.Role, name string) {
		t.Helper()
		node, ok := p.Semantics().Find(role, name)
		if !ok {
			t.Fatalf("missing %v %q:\n%s", role, name, p.Semantics().String())
		}
		p.Click(node.Rect.Origin.Add(ggui.Pt(node.Rect.Size.W/2, node.Rect.Size.H/2)))
		p.Frame()
		p.Frame()
	}

	// 1. Model picker is shown for Claude (not only OMP) and selects a model.
	clickNode(ggui.RoleButton, T("Model"))
	clickNode(ggui.RoleMenuItem, "Opus 4.6")
	if got := signal.Peek(l.Form).Model; got != "claude-opus-4-6" {
		t.Fatalf("selected model = %q, want claude-opus-4-6", got)
	}

	// 2. Effort picker opens and selects "high".
	clickNode(ggui.RoleButton, T("Effort"))
	clickNode(ggui.RoleButton, "High")
	if got := signal.Peek(l.Form).Effort; got != "high" {
		t.Fatalf("selected effort = %q, want high", got)
	}

	// 3. Picking a fixed-effort model clears the stale effort override.
	clickNode(ggui.RoleButton, T("Model"))
	clickNode(ggui.RoleMenuItem, "Haiku 4.5")
	if f := signal.Peek(l.Form); f.Model != "claude-haiku-4-5" || f.Effort != "" {
		t.Fatalf("after fixed-effort model: model=%q effort=%q, want haiku + empty effort", f.Model, f.Effort)
	}

	// 4. Selecting Default resets the model override back to empty.
	clickNode(ggui.RoleButton, T("Model"))
	clickNode(ggui.RoleMenuItem, T("Default"))
	if got := signal.Peek(l.Form).Model; got != "" {
		t.Fatalf("after Default: model = %q, want empty", got)
	}

	// 5. /model slash command opens the model picker for non-OMP agents too.
	signal.Update(l.Form, func(f newSession) newSession { f.Prompt = "/model"; return f })
	p.Frame()
	clickNode(ggui.RoleButton, T("Start session"))
	if !signal.Peek(l.Models.picker.open) {
		t.Fatalf("/model did not open model picker for claude")
	}
	signal.Set(l.Models.picker.open, false)
	p.Frame()

	// 6. YOLO toggle overrides default false -> *true and toggles back to nil.
	clickNode(ggui.RoleButton, T("Skip permissions (YOLO)"))
	if y := signal.Peek(l.Form).Yolo; y == nil || !*y {
		t.Fatalf("yolo after first click = %v, want *true", y)
	}
	clickNode(ggui.RoleButton, T("Skip permissions (YOLO)"))
	if y := signal.Peek(l.Form).Yolo; y != nil {
		t.Fatalf("yolo after second click = %v, want nil (default)", *y)
	}

	// 5. Session name toggle reveals the Session name field.
	clickNode(ggui.RoleButton, T("Session name"))
	if _, ok := p.Semantics().Find(ggui.RoleTextField, T("Session name")); !ok {
		t.Fatalf("missing Session name text field after toggle:\n%s", p.Semantics().String())
	}

	// 6. Worktree toggle reveals both Branch and Base branch fields.
	clickNode(ggui.RoleButton, T("Work in a new worktree"))
	if _, ok := p.Semantics().Find(ggui.RoleTextField, T("Branch")); !ok {
		t.Fatalf("missing Branch text field:\n%s", p.Semantics().String())
	}
	if _, ok := p.Semantics().Find(ggui.RoleTextField, T("Base branch")); !ok {
		t.Fatalf("missing Base branch text field:\n%s", p.Semantics().String())
	}

	// 7. Switching to a YOLO-default profile resets overrides, and toggling YOLO overrides it to *false.
	l.setAgent("claude:yolo")
	p.Frame()
	if f := signal.Peek(l.Form); f.Model != "" || f.Effort != "" || f.Yolo != nil {
		t.Fatalf("setAgent did not reset overrides: %+v", f)
	}
	clickNode(ggui.RoleButton, T("Skip permissions (YOLO)"))
	if y := signal.Peek(l.Form).Yolo; y == nil || *y {
		t.Fatalf("yolo override on yolo-default profile = %v, want *false", y)
	}
}

// refusedProject names a folder launchTestModel's daemon starts no session in.
const refusedProject = "refused"

// launchTestModel is a model linked to a daemon that gives the sessions it is
// asked to open to the channel, and stages files under /staged.
func launchTestModel(t *testing.T) (*model, <-chan *protocol.OpenSession) {
	t.Helper()
	return fakeDaemonModel(t, nil)
}

// fakeDaemonModel is launchTestModel with the requests answer takes, for
// which it reports true, answered by it.
func fakeDaemonModel(t *testing.T, answer func(*transport.Stream, *protocol.Envelope) bool) (*model, <-chan *protocol.OpenSession) {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	sockDir, err := os.MkdirTemp("", "mk*")
	if err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	openCh := make(chan *protocol.OpenSession, 2)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				s := transport.NewStream(conn)
				defer s.Close()
				for {
					env, err := s.Recv()
					if err != nil {
						return
					}
					if answer != nil && answer(s, env) {
						continue
					}
					switch env.Type() {
					case protocol.TypeHello:
						_ = s.Send(protocol.TypeWelcome, env.GetId(), &protocol.Welcome{
							Node: &protocol.Node{Id: "local", Name: "local", Revision: protocol.Revision},
						})
					case protocol.TypeListAgentModels:
						_ = s.Send(protocol.TypeAgentModels, env.GetId(), &protocol.AgentModels{
							Models: []*protocol.AgentModel{
								{Id: "claude-opus-4-6", Name: "Opus 4.6", Efforts: []string{"low", "medium", "high", "max"}},
							},
						})
					case protocol.TypeReadFile: // as makod answers for an image over its cap
						req, _ := protocol.Body[*protocol.ReadFile](env)
						_ = s.Send(protocol.TypeFile, env.GetId(), &protocol.File{Path: req.GetPath(), Binary: true, Truncated: true})
					case protocol.TypeStageFile:
						req, _ := protocol.Body[*protocol.StageFile](env)
						_ = s.Send(protocol.TypeStaged, env.GetId(), &protocol.Staged{Path: "/staged/" + req.GetNodeId() + "/" + req.GetName()})
					case protocol.TypeOpenSession:
						req, _ := protocol.Body[*protocol.OpenSession](env)
						openCh <- req
						if filepath.Base(req.GetProject()) == refusedProject {
							time.Sleep(100 * time.Millisecond) // for a test to close the tab first
							_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "refused"})
							continue
						}
						_ = s.Send(protocol.TypeSessionInfo, env.GetId(), &protocol.SessionInfo{
							Id: "s-launch-1", NodeId: "local", Agent: req.GetAgent(), Project: req.GetProject(), Name: req.GetName(),
						})
					}
				}
			}()
		}
	}()

	cfg := config.Default()
	cfg.NodeID = "local"
	m := newModel(cfg, sock)
	m.link.setEmbedded(sock)
	m.link.setLinked(true)
	t.Cleanup(func() { m.link.hangUp() })
	self := &protocol.Node{
		Id:       "local",
		Name:     "local",
		Source:   "self",
		Revision: protocol.Revision,
		Agents:   []*protocol.AgentInfo{{Name: "claude"}},
	}
	signal.Set(m.sessions.Conn, connState{OK: true, Self: self})
	signal.Set(m.sessions.Nodes, []*protocol.Node{self})
	signal.Set(m.sessions.Agents, []string{"claude"})
	t.Cleanup(m.shutdown) // it writes into MAKO_HOME until then
	return m, openCh
}

func TestNewSessionStartSendsOverrides(t *testing.T) {
	m, openCh := launchTestModel(t)

	yoloOn := true
	l := m.openNew("local", "/work/repo")
	tabID := m.layout.peekActiveTab()
	signal.Set(l.Form, newSession{
		Agent:    "claude",
		Model:    "claude-opus-4-6",
		Effort:   "high",
		Yolo:     &yoloOn,
		Name:     "Fix login",
		NodeID:   "local",
		Project:  "/work/repo",
		Worktree: true,
		Branch:   "feat/login",
		Base:     "develop",
		Prompt:   "Fix the login flow",
	})
	p := ggui.ProbeBuilder(func() ggui.Widget { return launchBox(m, tabID, l) }, ggui.Sz(840, 480))
	defer p.Close()
	m.post = p.Post
	p.Frame()
	startBtn, ok := p.Semantics().Find(ggui.RoleButton, T("Start session"))
	if !ok {
		t.Fatalf("missing Start session button:\n%s", p.Semantics().String())
	}
	p.Click(startBtn.Rect.Origin.Add(ggui.Pt(startBtn.Rect.Size.W/2, startBtn.Rect.Size.H/2)))
	p.Frame()

	select {
	case req := <-openCh:
		if req.GetAgent() != "claude" || req.GetModel() != "claude-opus-4-6" || req.GetEffort() != "high" {
			t.Fatalf("model/effort = (%q, %q, %q)", req.GetAgent(), req.GetModel(), req.GetEffort())
		}
		if req.Yolo == nil || !*req.Yolo {
			t.Fatalf("yolo = %v, want *true", req.Yolo)
		}
		if req.GetName() != "Fix login" {
			t.Fatalf("name = %q, want Fix login", req.GetName())
		}
		if wt := req.GetWorktree(); wt == nil || wt.GetBranch() != "feat/login" || wt.GetBase() != "develop" {
			t.Fatalf("worktree = %+v, want branch=feat/login base=develop", wt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for OpenSession RPC")
	}
}
