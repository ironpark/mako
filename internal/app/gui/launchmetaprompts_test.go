package gui

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// launchPromptsProbe is a new session's box for f, its prompt focused, linked
// to a daemon that has the meta prompts items and answers a run of one with
// run, nil for never. runs is given what is asked to run.
func launchPromptsProbe(t *testing.T, f newSession, items []*protocol.MetaPromptInfo, run func(*protocol.RunMetaPrompt) *protocol.MetaPromptEvent) (m *model, id string, l *launchState, p *ggui.Probe, runs <-chan *protocol.RunMetaPrompt, opened <-chan *protocol.OpenSession) {
	t.Helper()
	asked := make(chan *protocol.RunMetaPrompt, 4)
	m, opened = fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		switch env.Type() {
		case protocol.TypeListMetaPrompts:
			_ = s.Send(protocol.TypeMetaPrompts, env.GetId(), &protocol.MetaPrompts{Items: items})
		case protocol.TypeRunMetaPrompt:
			req, _ := protocol.Body[*protocol.RunMetaPrompt](env)
			asked <- req
			if ev := run(req); ev != nil {
				_ = s.Send(protocol.TypeMetaPromptEvent, env.GetId(), ev)
			}
		default:
			return false
		}
		return true
	})
	l = m.openNew("local", f.Project)
	id = m.layout.peekActiveTab()
	f.NodeID = "local"
	signal.Set(l.Form, f)
	p = ggui.ProbeBuilder(func() ggui.Widget { return launchBox(m, id, l) }, ggui.Sz(840, 620))
	t.Cleanup(p.Close)
	m.post = p.Post
	p.Frame()
	field, ok := p.Semantics().Find(ggui.RoleTextField, T("First prompt"))
	if !ok {
		t.Fatalf("no first prompt:\n%s", p.Semantics())
	}
	p.Click(field.Rect.Origin.Add(ggui.Pt(10, field.Rect.Size.H/2)))
	return m, id, l, p, asked, opened
}

func shown(p *ggui.Probe, text string) func() bool {
	return func() bool { return strings.Contains(p.Semantics().String(), text) }
}

func noneOpened(t *testing.T, opened <-chan *protocol.OpenSession) {
	t.Helper()
	select {
	case req := <-opened:
		t.Fatalf("started a session with %q", req.GetPrompt())
	case <-time.After(100 * time.Millisecond):
	}
}

var launchTestPrompts = []*protocol.MetaPromptInfo{
	{Name: "autopilot", Scope: "user", Mode: "prompt", Description: "Watch the repositories", Args: []*protocol.MetaPromptArg{{Name: "repos", Type: "string"}}},
	{Name: "audit", Scope: "project", Mode: "prompt", Description: "Audit a folder", Args: []*protocol.MetaPromptArg{{Name: "folder", Type: "string", Required: true}}},
	{Name: "codexonly", Scope: "user", Mode: "prompt", Description: "For Codex", Agents: []string{"codex"}},
}

func promptOutput(out string) func(*protocol.RunMetaPrompt) *protocol.MetaPromptEvent {
	return func(*protocol.RunMetaPrompt) *protocol.MetaPromptEvent {
		return &protocol.MetaPromptEvent{Done: true, Mode: "prompt", Output: out}
	}
}

// A new session's prompt lists the meta prompts for its agent, Tab completes
// one, and Enter starts the session with what it makes.
func TestNewSessionStartsWithMetaPrompt(t *testing.T) {
	_, _, l, p, runs, opened := launchPromptsProbe(t, newSession{Agent: "claude", Project: "/work/repo", Model: "opus"}, launchTestPrompts, promptOutput("Watch Mogwa."))
	p.Text("//au")
	probeUntil(t, p, "the meta prompts listed", shown(p, "//autopilot"))
	if sem := p.Semantics().String(); !strings.Contains(sem, "//audit") || strings.Contains(sem, "//codexonly") {
		t.Fatalf("listed other meta prompts than claude's:\n%s", sem)
	}
	p.Type(ggui.Mods{}, ggui.KeyTab)
	p.Frame()
	if got := signal.Peek(l.Form).Prompt; got != "//autopilot " {
		t.Fatalf("Tab completed to %q", got)
	}
	p.Text("Mogwa")
	p.Type(ggui.Mods{}, ggui.KeyEnter)

	var req *protocol.OpenSession
	probeUntil(t, p, "the session started", func() bool {
		select {
		case req = <-opened:
			return true
		default:
			return false
		}
	})
	if want := metaPromptMark("autopilot") + "\nWatch Mogwa."; req.GetPrompt() != want {
		t.Fatalf("started with %q, want %q", req.GetPrompt(), want)
	}
	run := <-runs
	if run.GetName() != "autopilot" || strings.TrimSpace(run.GetArgs()) != "Mogwa" || run.GetSessionId() != "" || run.GetProjectDir() != "/work/repo" {
		t.Fatalf("ran %v", run)
	}
	if b := run.GetBuiltins(); b["agent"] != "claude" || b["profile"] != "" || b["model"] != "opus" || b["project"] != "/work/repo" {
		t.Fatalf("built-in variables = %v", b)
	}
}

// Enter on a listed meta prompt that needs an argument leaves room for it; a
// call without it starts nothing and says why.
func TestNewSessionKeepsWrongMetaPromptCall(t *testing.T) {
	_, _, l, p, runs, opened := launchPromptsProbe(t, newSession{Agent: "claude"}, launchTestPrompts, promptOutput("no"))
	p.Text("//aud")
	probeUntil(t, p, "the meta prompt listed", shown(p, "//audit"))
	p.Type(ggui.Mods{}, ggui.KeyEnter)
	p.Frame()
	if got := signal.Peek(l.Form).Prompt; got != "//audit " {
		t.Fatalf("Enter took the meta prompt as %q", got)
	}
	p.Type(ggui.Mods{}, ggui.KeyEscape) // closes the list of its arguments
	p.Type(ggui.Mods{}, ggui.KeyEnter)
	probeUntil(t, p, "the missing argument told", func() bool { return signal.Peek(l.Err) == Tf("%s is required", "folder") })
	if got := signal.Peek(l.Form).Prompt; got != "//audit " || signal.Peek(l.Starting) || len(runs) > 0 {
		t.Fatalf("prompt %q, starting %v, %d runs", got, signal.Peek(l.Starting), len(runs))
	}
	noneOpened(t, opened)
}

// Escape cancels a meta prompt still running, and closing the tab does too:
// neither starts the session.
func TestNewSessionCancelsRunningMetaPrompt(t *testing.T) {
	for _, how := range []string{"escape", "close"} {
		t.Run(how, func(t *testing.T) {
			m, id, l, p, runs, opened := launchPromptsProbe(t, newSession{Agent: "claude", Prompt: "//autopilot"}, launchTestPrompts,
				func(*protocol.RunMetaPrompt) *protocol.MetaPromptEvent { return nil })
			m.submitLaunch(id)
			probeUntil(t, p, "the meta prompt running", func() bool { return len(runs) == 1 })
			p.Frame()
			if !signal.Peek(l.Starting) || !shown(p, T("Running meta prompt…"))() {
				t.Fatalf("the run is not shown:\n%s", p.Semantics())
			}
			if how == "close" {
				m.closeLaunch(id)
			} else {
				p.Type(ggui.Mods{}, ggui.KeyEscape)
				p.Frame()
				if got := signal.Peek(l.Form).Prompt; got != "//autopilot" {
					t.Fatalf("Escape left the prompt %q", got)
				}
			}
			if signal.Peek(l.Prompts.running) || signal.Peek(l.Starting) || l.Prompts.runCancel != nil {
				t.Fatal("the meta prompt still runs")
			}
			noneOpened(t, opened)
		})
	}
}

// A workflow has done its work once it ran: no session starts for it.
func TestNewSessionWorkflowStartsNoSession(t *testing.T) {
	m, id, l, p, _, opened := launchPromptsProbe(t, newSession{Agent: "claude", Prompt: "//autopilot"}, launchTestPrompts,
		func(*protocol.RunMetaPrompt) *protocol.MetaPromptEvent {
			return &protocol.MetaPromptEvent{Done: true, Mode: "workflow", Output: "Done."}
		})
	m.submitLaunch(id)
	probeUntil(t, p, "the prompt cleared", func() bool { return signal.Peek(l.Form).Prompt == "" })
	if signal.Peek(l.Starting) {
		t.Fatal("the tab still starts a session")
	}
	noneOpened(t, opened)
}

// A session that does not start leaves the call in its tab, not what it made.
func TestNewSessionKeepsMetaPromptCallWhenRefused(t *testing.T) {
	m, id, l, p, _, opened := launchPromptsProbe(t, newSession{Agent: "claude", Project: "/work/" + refusedProject, Prompt: "//autopilot"}, launchTestPrompts, promptOutput("Watch."))
	m.submitLaunch(id)
	probeUntil(t, p, "the refusal told", func() bool { return strings.Contains(signal.Peek(l.Err), "refused") })
	if got := signal.Peek(l.Form).Prompt; got != "//autopilot" || signal.Peek(l.Starting) {
		t.Fatalf("prompt %q, starting %v", got, signal.Peek(l.Starting))
	}
	if req := <-opened; !strings.HasSuffix(req.GetPrompt(), "\nWatch.") {
		t.Fatalf("started with %q", req.GetPrompt())
	}
}

// What only looks like a call is an ordinary first prompt, and a meta prompt
// for one agent is not given to others compared with it.
func TestNewSessionMetaPromptsOfOthers(t *testing.T) {
	m, id, _, p, _, opened := launchPromptsProbe(t, newSession{Agent: "claude", Prompt: "//nothing here"}, launchTestPrompts, promptOutput("no"))
	m.submitLaunch(id)
	probeUntil(t, p, "the session started", func() bool { return len(opened) == 1 })
	if req := <-opened; req.GetPrompt() != "//nothing here" {
		t.Fatalf("started with %q", req.GetPrompt())
	}

	id2, l := m.newLaunch(newSession{Agent: "codex", NodeID: "local"})
	signal.Set(l.Prompts.entries, []metaPromptEntry{metaPromptFromInfo(launchTestPrompts[2])})
	names := func() (out []string) {
		for _, it := range signal.Untrack(func() []menuItem { return m.metaPromptItems(m.launchMetaPrompts(id2, l), "//") }) {
			out = append(out, it.name)
		}
		return out
	}
	if got := names(); !slices.Equal(got, []string{"//codexonly"}) {
		t.Fatalf("codex is offered %v", got)
	}
	signal.Update(l.Form, func(f newSession) newSession { f.RaceTargets = []string{"claude"}; return f })
	if got := names(); len(got) != 0 {
		t.Fatalf("codex compared with claude is offered %v", got)
	}
}

// The daemon runs a meta prompt for a session not started yet.
func TestNewSessionMetaPromptOnDaemon(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	repo := t.TempDir()
	initTestGitRepo(t, repo)
	dir := filepath.Join(repo, ".mako", "meta-prompts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "look.md"), []byte("---\nargs:\n  - {name: at, type: string, required: true}\n---\nLook at {{at}} in {{project}} as {{agent}}.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d, cfg := startTestMetaDaemon(t, nil)
	m := newModel(cfg, d.Socket())
	m.link.setEmbedded(d.Socket())
	m.link.setLinked(true)
	t.Cleanup(func() { m.link.hangUp() })
	id, l := m.sessions.nextLaunch(newSession{Agent: "claude", Project: repo})
	p := ggui.ProbeBuilder(func() ggui.Widget { return ggui.Empty() }, ggui.Sz(100, 100))
	defer p.Close()
	m.post = p.Post
	var got string
	m.expandDraft(m.launchMetaPrompts(id, l), "//look docs", func(prompt string) { got = prompt })
	probeUntil(t, p, "the meta prompt ran", func() bool { return got != "" || signal.Peek(l.Err) != "" })
	if want := metaPromptMark("look") + "\nLook at docs in " + repo + " as claude."; strings.TrimSpace(got) != want {
		t.Fatalf("made %q (%s), want %q", got, signal.Peek(l.Err), want)
	}
}
