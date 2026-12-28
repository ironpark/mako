package gui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/osc7501"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/agentcli"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// cloudModel is a window on a node that offers claude and codex, and Claude
// Code's cloud sessions when cloud says so.
func cloudModel(t *testing.T, cloud bool) (*model, *launchState, *ggui.Probe) {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)
	m := newModel(config.Default(), "")
	self := &protocol.Node{Id: "studio", Name: "MacStudio", Source: "self", Agents: []*protocol.AgentInfo{{Name: "claude"}, {Name: "codex"}}}
	if cloud {
		self.Agents = append(self.Agents, &protocol.AgentInfo{Name: agentcli.CloudAgent})
	}
	signal.Set(m.sessions.Conn, connState{OK: true, Self: self})
	signal.Set(m.sessions.Nodes, []*protocol.Node{self})
	id, l := m.newLaunch(newSession{Agent: "codex", NodeID: "studio", Project: "/w/app", Worktree: true, Prompt: "Fix it"})
	p := ggui.ProbeBuilder(func() ggui.Widget { return launchBox(m, id, l) }, ggui.Sz(900, 600))
	t.Cleanup(p.Close)
	p.Frame()
	return m, l, p
}

func press(t *testing.T, p *ggui.Probe, role ggui.Role, name string) {
	t.Helper()
	n, ok := p.Semantics().Find(role, name)
	if !ok {
		t.Fatalf("no %q:\n%s", name, p.Semantics().String())
	}
	p.Click(n.Rect.Origin.Add(ggui.Pt(n.Rect.Size.W/2, n.Rect.Size.H/2)))
	p.Frame()
}

func TestNewSessionRunsInTheCloudAndBack(t *testing.T) {
	m, l, p := cloudModel(t, true)
	press(t, p, ggui.RoleMenu, T("Environment"))
	press(t, p, ggui.RoleMenuItem, T("claude cloud"))
	f := signal.Peek(l.Form)
	if f.Agent != agentcli.CloudAgent || f.Worktree || f.Prompt != "Fix it" || f.Project != "/w/app" {
		t.Fatalf("in the cloud: %+v", f)
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, T("Work in a new worktree")); ok {
		t.Error("a cloud session offers a worktree of the folder's")
	}

	// The next new session is not in the cloud for this one having been.
	m.sessions.noteLastAgent(f.Agent)
	if got := m.defaultSessionAgent("studio"); isCloudTarget(got) {
		t.Errorf("new sessions default to %q", got)
	}

	press(t, p, ggui.RoleMenu, T("Environment"))
	press(t, p, ggui.RoleMenuItem, Tf("%s (Local)", "MacStudio"))
	if f := signal.Peek(l.Form); isCloudTarget(f.Agent) || f.NodeID != "studio" {
		t.Fatalf("back on the node: %+v", f)
	}
}

func TestCloudIsOfferedWhereTheNodeHasIt(t *testing.T) {
	_, _, p := cloudModel(t, false)
	press(t, p, ggui.RoleMenu, T("Environment"))
	if _, ok := p.Semantics().Find(ggui.RoleMenuItem, T("claude cloud")); ok {
		t.Error("offered by a node without it")
	}
	if got := sessionAgentTargets([]string{"claude", agentcli.CloudAgent, "codex"}); !slices.Equal(got, []string{"claude", "codex"}) {
		t.Errorf("agents to pick %q", got)
	}
}

// attachModel is a window whose daemon attaches files as answer says.
func attachModel(t *testing.T, answer func(*protocol.ForgeRun) (string, error)) (*model, <-chan *protocol.OpenSession) {
	t.Helper()
	return fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		if env.Type() != protocol.TypeForgeRun {
			return false
		}
		req, _ := protocol.Body[*protocol.ForgeRun](env)
		if note, err := answer(req); err != nil {
			_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: err.Error()})
		} else {
			_ = s.Send(protocol.TypeGitResult, env.GetId(), &protocol.GitResult{Output: note})
		}
		return true
	})
}

func TestCloudSessionStartsWithItsFiles(t *testing.T) {
	refuse := true
	project := t.TempDir()
	m, opened := attachModel(t, func(r *protocol.ForgeRun) (string, error) {
		if r.GetOp() != protocol.ForgeOpAttach || r.GetRoot() != project || !slices.Equal(r.GetPaths(), []string{"/tmp/a.png"}) {
			t.Errorf("asked %v", r)
		}
		if refuse {
			return "", errors.New("not private")
		}
		return "Fetch it so.", nil
	})
	l := m.openNew("local", project)
	id := m.layout.peekActiveTab()
	l.setCloud(agentcli.CloudAgent, "")
	l.attach([]string{"/tmp/a.png"})
	p := ggui.ProbeBuilder(func() ggui.Widget { return launchView(m, id) }, ggui.Sz(900, 600))
	defer p.Close()
	m.post = p.Post
	p.Frame()

	m.submitLaunch(id)
	probeUntil(t, p, "why it does not start", func() bool { return strings.Contains(signal.Peek(l.Err), "not private") })
	if signal.Peek(l.Starting) || len(signal.Peek(l.Form).Attached) != 1 || len(opened) != 0 {
		t.Fatal("not left to be started again with its file")
	}
	refuse = false
	m.submitLaunch(id)
	if got := nextOpen(t, p, opened).GetPrompt(); got != "/tmp/a.png\n\nFetch it so." {
		t.Errorf("started with %q", got)
	}
}

func TestMessageToACloudSessionTakesItsFiles(t *testing.T) {
	refuse := true
	m, _ := attachModel(t, func(*protocol.ForgeRun) (string, error) {
		if refuse {
			return "", errors.New("not private")
		}
		return "Fetch it so.", nil
	})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "local", Agent: agentcli.CloudAgent, Project: t.TempDir()}})
	sent := make(chan string, 1)
	m.hostDial = func(context.Context) (hostActor, error) {
		return hostActorFunc(func(_ context.Context, a *protocol.SessionAction) (*protocol.SessionActionResult, error) {
			if prompt := a.GetSendPrompt(); prompt != nil {
				sent <- prompt.GetText()
			}
			return &protocol.SessionActionResult{Seq: 1}, nil
		}), nil
	}
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Text("") }, ggui.Sz(100, 100))
	defer p.Close()
	m.post = p.Post
	state := m.chatState("s")
	m.setComposerDraft("s", "look")
	m.attachTo("s", []string{"/tmp/a.png"})

	m.sendComposer("s")
	probeUntil(t, p, "why it is not sent", func() bool { return strings.Contains(state.host.sendNote, "not private") })
	if len(sent) != 0 || m.composerDraft("s") != "look" || !slices.Equal(signal.Peek(state.attached), []string{"/tmp/a.png"}) || state.sendingMarks {
		t.Fatalf("left %q with %q", m.composerDraft("s"), signal.Peek(state.attached))
	}
	refuse = false
	m.sendComposer("s")
	if got := nextSent(t, p, sent); got != "look /tmp/a.png\n\nFetch it so." {
		t.Errorf("sent %q", got)
	}
}

// A cloud session is a chat, but for a question only its terminal can take.
func TestCloudSessionShowsAsChat(t *testing.T) {
	m, _, _ := cloudModel(t, true)
	info := &protocol.SessionInfo{Id: "s1", NodeId: "studio", Agent: agentcli.CloudAgent, State: protocol.StateRunning, Caps: registry.Caps(agentcli.CloudAgent)}
	show := func(state, kind string) bool {
		s := proto.CloneOf(info)
		s.ProgramStatus = &protocol.ProgramStatus{State: state, Kind: kind}
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s})
		return signal.Untrack(func() bool { return m.chatOn("s1") })
	}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{info})
	m.setChatMode("s1", true)
	if !show(osc7501.StateWorking, "") || show(osc7501.StateBlocked, osc7501.KindPermission) || !show(osc7501.StateBlocked, osc7501.KindQuestion) || !show(osc7501.StateDone, "") {
		t.Error("chat and terminal shown at the wrong times")
	}
}

// Settings has the cloud sessions on claude's page, not as another agent.
func TestCloudSettingsAreClaudes(t *testing.T) {
	m, _, _ := cloudModel(t, true)
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Scroll(agentSettings(m)) }, ggui.Sz(1100, 1400))
	defer p.Close()
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleButton, Tf("%s settings", agentcli.CloudAgent)); ok {
		t.Error("the cloud is an agent of its own in the list")
	}
	press(t, p, ggui.RoleButton, Tf("%s settings", claudeAgent))
	if !strings.Contains(p.Semantics().String(), T("claude cloud")) {
		t.Error("the cloud's settings have no title")
	}
	for _, name := range []string{Tf("Avatar of %s", agentcli.CloudAgent), foldName(agentcli.CloudAgent, T("Access")), foldName(agentcli.CloudAgent, T("Flags and variables"))} {
		if _, ok := p.Semantics().Find(ggui.RoleButton, name); !ok {
			t.Errorf("no %q:\n%s", name, p.Semantics())
		}
	}
}

// The cloud's permission mode is picked there too, of those it has, and saved
// as any agent's.
func TestCloudPermissionModeIsPickedInSettings(t *testing.T) {
	m, _, _ := cloudModel(t, true)
	signal.Set(m.settings.AgentDraft, []agentDraft{{ID: 1, Agent: claudeAgent}, {ID: 2, Agent: agentcli.CloudAgent}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Scroll(agentSettings(m)) }, ggui.Sz(1100, 1600))
	defer p.Close()
	p.Frame()
	press(t, p, ggui.RoleButton, Tf("%s settings", claudeAgent))
	picker, ok := p.Find(Tf("%s permission", agentcli.CloudAgent))
	if !ok {
		t.Fatalf("no permission mode for the cloud:\n%s", p.Semantics())
	}
	p.Click(picker.Rect.Center())
	p.Frame()
	for mode, offered := range map[string]bool{"auto": true, "acceptEdits": true, "plan": true, "manual": false, agentspec.PermissionYOLO: false} {
		if _, ok := p.Find(permissionOptionLabel(mode)); ok != offered {
			t.Errorf("%s offered: %v", mode, ok)
		}
	}
	p.Tap(permissionOptionLabel("auto"))
	p.Frame()
	d := m.agentRow(2)
	if a, err := draftToAgentSpec(d); err != nil || a.Permission != "auto" {
		t.Errorf("saved as %+v, %v", a, err)
	}
}

// With attaching turned off in Settings, a cloud session is asked to take no
// more than text, whichever way it is sent a file.
func TestAttachingToTheCloudCanBeTurnedOff(t *testing.T) {
	ops := make(chan string, 2)
	m, _ := attachModel(t, func(r *protocol.ForgeRun) (string, error) {
		ops <- r.GetOp()
		return "", nil
	})
	signal.Set(m.settings.AgentDraft, []agentDraft{{ID: 1, Agent: claudeAgent}, {ID: 2, Agent: agentcli.CloudAgent}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Scroll(agentSettings(m)) }, ggui.Sz(1100, 1400))
	defer p.Close()
	m.post = p.Post
	p.Frame()
	press(t, p, ggui.RoleButton, Tf("%s settings", claudeAgent))
	for _, want := range []string{protocol.ForgeOpAttach, protocol.ForgeOpAttachText} {
		done := false
		m.attachForCloud("local", "/w/app", outgoing{files: []string{"/tmp/a.png"}}, func(outgoing, error) { done = true })
		probeUntil(t, p, "an answer", func() bool { return done })
		if got := <-ops; got != want {
			t.Errorf("asked %q, want %q", got, want)
		}
		press(t, p, ggui.RoleSwitch, T("Attach pictures and larger files"))
	}
}

func TestWithoutCloudKeepsItsProfiles(t *testing.T) {
	cloud := agentEntry{agent: agentDraft{Agent: agentcli.CloudAgent}, profiles: []agentDraft{{Agent: agentcli.CloudAgent, Profile: "bare", IsProfile: true}}}
	claude := agentEntry{agent: agentDraft{Agent: claudeAgent}, profiles: []agentDraft{{Agent: claudeAgent, Profile: "work", IsProfile: true}}}
	rest, got := withoutCloud([]agentEntry{claude, cloud})
	if got == nil || len(rest) != 1 || len(rest[0].profiles) != 2 || len(claude.profiles) != 1 {
		t.Errorf("claude and its cloud came to %+v and %+v", rest, got)
	}
	if rest, got := withoutCloud([]agentEntry{cloud}); got != nil || len(rest) != 1 {
		t.Errorf("without claude the cloud came to %+v and %+v", rest, got)
	}
}

func TestRemoteEmptyOrWindowsNodeDoesNotOfferCloud(t *testing.T) {
	m, l, p := cloudModel(t, true)
	win := &protocol.Node{Id: "win", Name: "WinBox", Os: "windows", TrustsUs: true, Link: protocol.LinkUp}
	empty := &protocol.Node{Id: "old", Name: "OldNode", Os: "linux", TrustsUs: true, Link: protocol.LinkUp}
	self := signal.Peek(m.sessions.Conn).Self
	signal.Set(m.sessions.Nodes, []*protocol.Node{self, win, empty})
	signal.Set(m.sessions.Agents, []string{"claude", agentcli.CloudAgent})
	for _, nid := range []string{"win", "old"} {
		signal.Update(l.Form, func(f newSession) newSession { f.NodeID = nid; f.Agent = "claude"; return f })
		p.Frame()
		press(t, p, ggui.RoleMenu, T("Environment"))
		if _, ok := p.Semantics().Find(ggui.RoleMenuItem, T("claude cloud")); ok {
			t.Fatalf("node %q falsely offered Claude cloud", nid)
		}
		p.Key("escape")
		p.Frame()
	}
}
