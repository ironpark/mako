package gui

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/agentcli"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// launchPromptsProbe is a new session's box for f, its prompt focused, linked
// to a daemon that has the meta prompts items and answers a run of one with
// run, nil for never. runs is given what is asked to run.
func launchPromptsProbe(t *testing.T, f newSession, items []*protocol.MetaPromptInfo, run func(*protocol.RunMetaPrompt) *protocol.MetaPromptEvent) (m *model, id string, l *launchState, p *ggui.Probe, runs <-chan *protocol.RunMetaPrompt, opened <-chan *protocol.OpenSession) {
	t.Helper()
	return launchListsProbe(t, f, func(*protocol.ListMetaPrompts, func(proto.Message)) proto.Message {
		return &protocol.MetaPrompts{Items: items}
	}, run)
}

// launchListsProbe is launchPromptsProbe with the lists list answers: a
// *protocol.MetaPrompts or *protocol.Error, or nil to answer later.
func launchListsProbe(t *testing.T, f newSession, list func(req *protocol.ListMetaPrompts, later func(proto.Message)) proto.Message, run func(*protocol.RunMetaPrompt) *protocol.MetaPromptEvent) (m *model, id string, l *launchState, p *ggui.Probe, runs <-chan *protocol.RunMetaPrompt, opened <-chan *protocol.OpenSession) {
	t.Helper()
	asked := make(chan *protocol.RunMetaPrompt, 4)
	var heldList atomic.Bool
	m, opened = fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		switch env.Type() {
		case protocol.TypeListMetaPrompts:
			req, _ := protocol.Body[*protocol.ListMetaPrompts](env)
			answer := func(res proto.Message) {
				switch res := res.(type) {
				case *protocol.MetaPrompts:
					_ = s.Send(protocol.TypeMetaPrompts, env.GetId(), res)
				case *protocol.Error:
					_ = s.Send(protocol.TypeError, env.GetId(), res)
				}
			}
			res := list(req, answer)
			if res == nil {
				heldList.Store(true)
			}
			answer(res)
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
	// Let any immediate ListMetaPrompts reply settle before clicking so the
	// suggestion popup above the composer box cannot shift the "Working
	// directory" menu under the click mid-dispatch.
	if l.Prompts.loading {
		probeUntil(t, p, "the initial meta prompts settled", func() bool {
			return !l.Prompts.loading || heldList.Load()
		})
	}
	focusLaunchField(t, p, T("First prompt"))
	return m, id, l, p, asked, opened
}

// focusLaunchField clicks the field name until that has the focus: what loads
// meanwhile may move it from under a click.
func focusLaunchField(t *testing.T, p *ggui.Probe, name string) {
	t.Helper()
	for range 10 {
		field, ok := p.Semantics().Find(ggui.RoleTextField, name)
		if !ok {
			t.Fatalf("no field %q:\n%s", name, p.Semantics())
		}
		p.Click(field.Rect.Origin.Add(ggui.Pt(10, field.Rect.Size.H/2)))
		if n, ok := p.Semantics().Focused(); ok && n.Role == ggui.RoleTextField && n.Name == name {
			return
		}
		p.Frame()
	}
	t.Fatalf("the field %q does not take the focus:\n%s", name, p.Semantics())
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
	{Name: "automate", Scope: "user", Mode: "prompt", Description: "Watch the repositories", Args: []*protocol.MetaPromptArg{{Name: "repos", Type: "string"}}},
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
	_, _, l, p, runs, opened := launchPromptsProbe(t, newSession{Agent: "claude", Project: "/work/repo", Model: "opus"}, launchTestPrompts, promptOutput("Watch harbor."))
	p.Text("//au")
	probeUntil(t, p, "the meta prompts listed", shown(p, "//automate"))
	if sem := p.Semantics().String(); !strings.Contains(sem, "//audit") || strings.Contains(sem, "//codexonly") {
		t.Fatalf("listed other meta prompts than claude's:\n%s", sem)
	}
	p.Type(ggui.Mods{}, ggui.KeyTab)
	p.Frame()
	if got := signal.Peek(l.Form).Prompt; got != "//automate " {
		t.Fatalf("Tab completed to %q", got)
	}
	p.Text("harbor")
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
	if want := metaPromptMark("automate") + "\nWatch harbor."; req.GetPrompt() != want {
		t.Fatalf("started with %q, want %q", req.GetPrompt(), want)
	}
	run := <-runs
	if run.GetName() != "automate" || strings.TrimSpace(run.GetArgs()) != "harbor" || run.GetSessionId() != "" || !run.GetFirstPrompt() || run.GetProjectDir() != "/work/repo" {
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
			m, id, l, p, runs, opened := launchPromptsProbe(t, newSession{Agent: "claude", Prompt: "//automate"}, launchTestPrompts,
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
				if got := signal.Peek(l.Form).Prompt; got != "//automate" {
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
	m, id, l, p, _, opened := launchPromptsProbe(t, newSession{Agent: "claude", Prompt: "//automate"}, launchTestPrompts,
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
	m, id, l, p, _, opened := launchPromptsProbe(t, newSession{Agent: "claude", Project: "/work/" + refusedProject, Prompt: "//automate"}, launchTestPrompts, promptOutput("Watch."))
	m.submitLaunch(id)
	probeUntil(t, p, "the refusal told", func() bool { return strings.Contains(signal.Peek(l.Err), "refused") })
	if got := signal.Peek(l.Form).Prompt; got != "//automate" || signal.Peek(l.Starting) {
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
	if err := os.WriteFile(filepath.Join(dir, "look.md"), []byte("---\nargs:\n  - {name: at, type: string, required: true}\n---\nLook at {{at}} in {{project}} as {{agent}}, on {{branch}} of {{repo}}.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d, cfg := startTestMetaDaemon(t, nil)
	m := newModel(cfg, d.Socket())
	m.link.setEmbedded(d.Socket())
	m.link.setLinked(true)
	signal.Set(m.sessions.Conn, connState{OK: true, Self: d.Self()})
	t.Cleanup(func() { m.link.hangUp() })
	gitIn(t, repo, "remote", "add", "origin", "https://example.com/acme/app.git")
	for _, tc := range []struct {
		name, on string
		form     newSession
	}{
		{"in the folder", "on main", newSession{}},
		{"on a new branch", "on agent/look", newSession{Worktree: true, Branch: "agent/look"}},
		{"on a branch the node names", "on ", newSession{Worktree: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.form.Agent, tc.form.Project = "claude", repo
			id, l := m.sessions.nextLaunch(tc.form)
			p := ggui.ProbeBuilder(func() ggui.Widget { return ggui.Empty() }, ggui.Sz(100, 100))
			defer p.Close()
			m.post = p.Post
			var got string
			m.expandDraft(m.launchMetaPrompts(id, l), "//look docs", func(prompt string) { got = prompt })
			probeUntil(t, p, "the meta prompt ran", func() bool { return got != "" || signal.Peek(l.Err) != "" })
			if want := metaPromptMark("look") + "\nLook at docs in " + repo + " as claude, " + tc.on + " of example.com/acme/app."; strings.TrimSpace(got) != want {
				t.Fatalf("made %q (%s), want %q", got, signal.Peek(l.Err), want)
			}
		})
	}
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// noneRun fails if a meta prompt is run, or a session started, in the next
// frames.
func noneRun(t *testing.T, p *ggui.Probe, runs <-chan *protocol.RunMetaPrompt, opened <-chan *protocol.OpenSession) {
	t.Helper()
	for range 10 {
		p.Frame()
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case run := <-runs:
		t.Fatalf("ran //%s in %q", run.GetName(), run.GetProjectDir())
	default:
	}
	noneOpened(t, opened)
}

// A form changed while its meta prompt is looked up or runs stops it: nothing
// runs in the folder picked since, and no session starts from the form as it
// was.
func TestNewSessionChangedWhileMetaPromptRuns(t *testing.T) {
	list := &protocol.MetaPrompts{Items: launchTestPrompts}
	t.Run("looked up", func(t *testing.T) {
		held := make(chan func(), 1)
		_, _, l, p, runs, opened := launchListsProbe(t, newSession{Agent: "claude", Project: "/work/a", Prompt: "//automate"},
			func(req *protocol.ListMetaPrompts, later func(proto.Message)) proto.Message {
				if req.GetProjectDir() == "/work/a" {
					held <- func() { later(list) }
					return nil
				}
				return list
			}, promptOutput("Watch."))
		p.Type(ggui.Mods{}, ggui.KeyEnter)
		answer := <-held
		l.setProject("/work/b")
		p.Frame()
		answer()
		noneRun(t, p, runs, opened)
		if signal.Peek(l.Starting) || signal.Peek(l.Err) == "" || signal.Peek(l.Form).Prompt != "//automate" {
			t.Fatalf("starting %v, told %q, prompt %q", signal.Peek(l.Starting), signal.Peek(l.Err), signal.Peek(l.Form).Prompt)
		}
	})
	t.Run("running", func(t *testing.T) {
		answer := make(chan struct{})
		_, _, l, p, runs, opened := launchPromptsProbe(t, newSession{Agent: "claude", Project: "/work/a", Prompt: "//automate"}, launchTestPrompts,
			func(*protocol.RunMetaPrompt) *protocol.MetaPromptEvent {
				<-answer
				return &protocol.MetaPromptEvent{Done: true, Mode: "prompt", Output: "Watch."}
			})
		p.Type(ggui.Mods{}, ggui.KeyEnter)
		probeUntil(t, p, "the meta prompt running", func() bool { return len(runs) == 1 })
		<-runs
		p.Text(" harbor")
		p.Frame()
		if signal.Peek(l.Starting) || signal.Peek(l.Prompts.running) {
			t.Error("the meta prompt still runs for the form as it was")
		}
		close(answer)
		noneRun(t, p, runs, opened)
	})
}

// A folder picked has its own meta prompts: those of the one before are
// neither listed nor taken for what a call there means.
func TestNewSessionFolderHasItsOwnMetaPrompts(t *testing.T) {
	inA := &protocol.MetaPrompts{Items: []*protocol.MetaPromptInfo{{Name: "olda", Scope: "project", Mode: "prompt"}}}
	inB := &protocol.MetaPrompts{Items: []*protocol.MetaPromptInfo{{Name: "newb", Scope: "project", Mode: "prompt"}}}
	for _, first := range []string{"slow", "failed"} {
		t.Run(first, func(t *testing.T) {
			var asked atomic.Int32
			held := make(chan func(), 1)
			m, id, l, p, runs, opened := launchListsProbe(t, newSession{Agent: "claude", Project: "/work/a"},
				func(req *protocol.ListMetaPrompts, later func(proto.Message)) proto.Message {
					if req.GetProjectDir() != "/work/b" {
						return inA
					}
					if asked.Add(1) > 1 {
						return inB
					}
					if first == "failed" {
						return &protocol.Error{Message: "busy"}
					}
					held <- func() { later(inB) }
					return nil
				}, promptOutput("New."))
			p.Text("//")
			probeUntil(t, p, "the first folder's listed", shown(p, "//olda"))
			l.setProject("/work/b")
			p.Frame()
			if got := signal.Peek(l.Prompts.entries); len(got) != 0 {
				t.Errorf("still lists //%s of the folder before", got[0].mp.Name)
			}
			answer := func() {}
			if first == "slow" {
				answer = <-held
			} else {
				probeUntil(t, p, "the second folder's list failed", func() bool { return !l.Prompts.loading })
			}
			signal.Update(l.Form, func(f newSession) newSession { f.Prompt = "//newb"; return f })
			m.submitLaunch(id)
			answer()
			req := nextOpen(t, p, opened)
			if want := metaPromptMark("newb") + "\nNew."; req.GetPrompt() != want {
				t.Fatalf("started with %q, want %q", req.GetPrompt(), want)
			}
			if run := <-runs; run.GetProjectDir() != "/work/b" {
				t.Fatalf("ran in %q", run.GetProjectDir())
			}
		})
	}
}

// The home folder has no branches or files to complete with, and keeps none
// of the project left.
func TestNewSessionHomeKeepsNoCompletions(t *testing.T) {
	m, id, l, _, _, _ := launchPromptsProbe(t, newSession{Agent: "claude", Project: "/work/a"}, launchTestPrompts, promptOutput("no"))
	by := m.launchMetaPrompts(id, l)
	m.readMetaPromptBranches(by)
	m.readMetaPromptFiles(by, "")
	signal.Set(l.Prompts.branches, []string{"feat"})
	signal.Set(l.Prompts.files, map[string][]fileCandidate{"": {{name: "a.go"}}})
	signal.Update(l.Form, func(f newSession) newSession { f.Project = ""; return f })
	m.readMetaPromptBranches(by)
	m.readMetaPromptFiles(by, "")
	if b, f := signal.Peek(l.Prompts.branches), signal.Peek(l.Prompts.files); len(b) != 0 || len(f) != 0 {
		t.Fatalf("completes with branches %v and files %v of the project left", b, f)
	}
}

// A meta prompt whose file is to be trusted runs once it is, unless its tab
// was closed or changed: the question goes then, and trusting runs nothing.
func TestNewSessionMetaPromptAwaitingTrust(t *testing.T) {
	for _, meanwhile := range []string{"", "close", "change"} {
		t.Run(pick(meanwhile == "", "trust", meanwhile), func(t *testing.T) {
			trusted := false
			m, id, l, p, runs, opened := launchPromptsProbe(t, newSession{Agent: "claude", Project: "/work/a", Prompt: "//automate"}, launchTestPrompts,
				func(*protocol.RunMetaPrompt) *protocol.MetaPromptEvent {
					if !trusted {
						trusted = true
						return &protocol.MetaPromptEvent{Done: true, UntrustedFile: &protocol.TrustedFile{Root: "/work/a", Path: ".mako/meta-prompts/automate.md"}}
					}
					return &protocol.MetaPromptEvent{Done: true, Mode: "prompt", Output: "Watch."}
				})
			m.submitLaunch(id)
			probeUntil(t, p, "the trust asked", func() bool { return signal.Peek(m.overlays.RepoTrust).File != nil })
			<-runs
			ask := signal.Peek(m.overlays.RepoTrust)
			switch meanwhile {
			case "close":
				m.closeLaunch(id)
			case "change":
				l.setProject("/work/b")
			}
			p.Frame()
			if gone := signal.Peek(m.overlays.RepoTrust).File == nil; gone != (meanwhile != "") {
				t.Errorf("the question gone: %v", gone)
			}
			ask.OnTrusted()
			if meanwhile != "" {
				noneRun(t, p, runs, opened)
				return
			}
			probeUntil(t, p, "the session started", func() bool { return len(opened) == 1 })
		})
	}
}

// Escape cancels a run from each field that Enter starts one from.
func TestNewSessionEscapeInEveryField(t *testing.T) {
	for _, field := range []string{"Session name", "Branch", "Base branch"} {
		t.Run(field, func(t *testing.T) {
			_, _, l, p, runs, opened := launchPromptsProbe(t, newSession{Agent: "claude", Prompt: "//automate", Name: "x", Worktree: true}, launchTestPrompts,
				func(*protocol.RunMetaPrompt) *protocol.MetaPromptEvent { return nil })
			focusLaunchField(t, p, T(field))
			p.Type(ggui.Mods{}, ggui.KeyEnter)
			probeUntil(t, p, "the meta prompt running", func() bool { return len(runs) == 1 })
			p.Frame()
			p.Type(ggui.Mods{}, ggui.KeyEscape)
			p.Frame()
			if signal.Peek(l.Prompts.running) || signal.Peek(l.Starting) {
				t.Fatal("Escape left the meta prompt running")
			}
			noneOpened(t, opened)
		})
	}
}

// The call stays what a new session is known by: a tab opened again for one
// that did not start has it, and so has a race, whose winner's commit is
// named after it. The agents get what it made.
func TestNewSessionIsKnownByItsMetaPromptCall(t *testing.T) {
	for _, race := range []bool{false, true} {
		t.Run(pick(race, "race", "session"), func(t *testing.T) {
			f := newSession{Agent: "claude", Project: "/work/" + refusedProject, Prompt: "//automate"}
			asked := 1
			if race {
				f.RaceTargets, asked = []string{"codex"}, 2
			}
			m, id, _, p, _, opened := launchPromptsProbe(t, f, launchTestPrompts, promptOutput("Watch."))
			m.toaster = newToaster()
			m.submitLaunch(id)
			for range asked {
				if req := nextOpen(t, p, opened); req.GetPrompt() != metaPromptMark("automate")+"\nWatch." {
					t.Fatalf("started with %q", req.GetPrompt())
				}
			}
			if race {
				if got := raceCommitMessage("codex", signal.Peek(m.Races.Groups)[0].Prompt); got != "Race winner codex: //automate" {
					t.Errorf("the winner is committed as %q", got)
				}
			}
			m.closeLaunch(id)
			var again *launchState
			probeUntil(t, p, "the tab opened again", func() bool {
				for _, tab := range m.layout.peekTabs() {
					if l := m.sessions.peekLaunch(tab); l != nil && signal.Peek(l.Err) != "" {
						again = l
					}
				}
				return again != nil
			})
			if got := signal.Peek(again.Form).Prompt; got != "//automate" {
				t.Fatalf("the tab opened again has %q", got)
			}
		})
	}
}

// A meta prompt refused for an agent compared names that agent.
func TestNewSessionNamesTheAgentNotServed(t *testing.T) {
	m, id, l, p, runs, opened := launchPromptsProbe(t, newSession{Agent: "codex", RaceTargets: []string{"claude"}, Prompt: "//codexonly"}, launchTestPrompts, promptOutput("no"))
	m.submitLaunch(id)
	probeUntil(t, p, "the refusal told", func() bool { return signal.Peek(l.Err) != "" })
	if got, want := signal.Peek(l.Err), Tf("//%s is not for %s", "codexonly", "claude"); got != want {
		t.Fatalf("told %q, want %q", got, want)
	}
	noneRun(t, p, runs, opened)
}

// The list follows where the session starts and its agents, not its name,
// and a shell's asks for none.
func TestNewSessionMetaPromptListFollowsItsTarget(t *testing.T) {
	lists := make(chan struct{}, 8)
	m, id, l, p, _, _ := launchListsProbe(t, newSession{Agent: "shell"}, func(*protocol.ListMetaPrompts, func(proto.Message)) proto.Message {
		lists <- struct{}{}
		return &protocol.MetaPrompts{Items: launchTestPrompts}
	}, promptOutput("no"))
	focusLaunchField(t, p, T("First prompt"))
	p.Text("//au")
	for range 10 {
		p.Frame()
		time.Sleep(10 * time.Millisecond)
	}
	if len(lists) > 0 {
		t.Error("a shell's prompt asked for the meta prompts")
	}

	l.setAgent("codex")
	signal.Set(l.Prompts.entries, []metaPromptEntry{metaPromptFromInfo(launchTestPrompts[2])})
	by, made := m.launchMetaPrompts(id, l), 0
	items := signal.Derived(func() int { made++; return len(m.metaPromptItems(by, "//")) })
	if signal.Peek(items) != 1 {
		t.Fatal("codex is not offered its meta prompt")
	}
	signal.Update(l.Form, func(f newSession) newSession { f.Name, f.Branch = "x", "y"; return f })
	if signal.Peek(items); made != 1 {
		t.Errorf("a name typed made the list %d times", made)
	}
	signal.Update(l.Form, func(f newSession) newSession { f.RaceTargets = []string{"claude"}; return f })
	if signal.Peek(items) != 0 {
		t.Error("codex compared with claude is still offered codex's")
	}
}

// A call whose meta prompts can't be listed starts no session with its text:
// the tab keeps it and says why. Only where there are none, as on a daemon too
// old or an SSH host without makod, is it taken as text.
func TestNewSessionKeepsCallWhenListFails(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  *protocol.Error
		sent bool
	}{
		{"failed", &protocol.Error{Message: "the SSH host is not connected"}, false},
		{"too old", &protocol.Error{Message: "unknown request", Code: protocol.CodeUnsupported}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, id, l, p, runs, opened := launchListsProbe(t, newSession{Agent: "claude", Prompt: "//automate harbor"},
				func(*protocol.ListMetaPrompts, func(proto.Message)) proto.Message { return tc.err }, promptOutput("no"))
			m.submitLaunch(id)
			if tc.sent {
				if req := nextOpen(t, p, opened); req.GetPrompt() != "//automate harbor" {
					t.Fatalf("started with %q", req.GetPrompt())
				}
				return
			}
			for range 20 {
				p.Frame()
				time.Sleep(10 * time.Millisecond)
			}
			noneRun(t, p, runs, opened)
			if got := signal.Peek(l.Err); !strings.Contains(got, tc.err.GetMessage()) || signal.Peek(l.Starting) || signal.Peek(l.Form).Prompt != "//automate harbor" {
				t.Fatalf("told %q, starting %v, prompt %q", got, signal.Peek(l.Starting), signal.Peek(l.Form).Prompt)
			}
		})
	}
}

// A node too old to be told that a meta prompt makes a first prompt is asked
// to be updated, and so is the window's own daemon, which passes it on. What
// only looks like a call starts a session there all the same.
func TestNewSessionMetaPromptOnOlderNode(t *testing.T) {
	for _, old := range []string{"local", "remote"} {
		t.Run(old, func(t *testing.T) {
			m, id, l, p, runs, opened := launchPromptsProbe(t, newSession{Agent: "claude", Prompt: "//automate"}, launchTestPrompts, promptOutput("no"))
			nodes := []*protocol.Node{
				{Id: "local", Name: "laptop", Source: "self", Revision: protocol.Revision},
				{Id: "remote", Name: "server", Revision: protocol.Revision},
			}
			on, _ := nodeIn(nodes, old)
			on.Revision = protocol.RevisionFirstMetaPrompt - 1
			signal.Set(m.sessions.Conn, connState{OK: true, Self: nodes[0]})
			signal.Set(m.sessions.Nodes, nodes)
			signal.Update(l.Form, func(f newSession) newSession { f.NodeID = "remote"; return f })
			m.submitLaunch(id)
			probeUntil(t, p, "the update asked for", func() bool { return signal.Peek(l.Err) != "" })
			if got, want := signal.Peek(l.Err), Tf("Update Mako on %s to start a session with a meta prompt.", on.GetName()); got != want {
				t.Fatalf("told %q, want %q", got, want)
			}
			noneRun(t, p, runs, opened)

			signal.Update(l.Form, func(f newSession) newSession { f.Prompt = "//nothing here"; return f })
			m.submitLaunch(id)
			if req := nextOpen(t, p, opened); req.GetPrompt() != "//nothing here" {
				t.Fatalf("started with %q", req.GetPrompt())
			}
		})
	}
}

// A meta prompt added since the list was read runs, also while the list is
// read again, or once that failed: the old list says nothing of it.
func TestNewSessionFindsMetaPromptAddedSince(t *testing.T) {
	added := &protocol.MetaPrompts{Items: append(slices.Clone(launchTestPrompts), &protocol.MetaPromptInfo{Name: "added", Scope: "user", Mode: "prompt"})}
	for _, refresh := range []string{"under way", "failed"} {
		t.Run(refresh, func(t *testing.T) {
			asked := make(chan struct{}, 8)
			m, id, l, p, _, opened := launchListsProbe(t, newSession{Agent: "claude"},
				func(*protocol.ListMetaPrompts, func(proto.Message)) proto.Message {
					asked <- struct{}{}
					switch len(asked) {
					case 1:
						return &protocol.MetaPrompts{Items: launchTestPrompts}
					case 2:
						if refresh == "failed" {
							return &protocol.Error{Message: "busy"}
						}
						return nil
					}
					return added
				}, promptOutput("New."))
			p.Text("//")
			probeUntil(t, p, "the meta prompts listed", shown(p, "//automate"))
			l.Prompts.read = time.Now().Add(-metaPromptsStale)
			p.Text("a")
			probeUntil(t, p, "the list read again", func() bool {
				return len(asked) == 2 && (refresh == "under way" || !l.Prompts.loading)
			})
			signal.Update(l.Form, func(f newSession) newSession { f.Prompt = "//added"; return f })
			m.submitLaunch(id)
			if req := nextOpen(t, p, opened); req.GetPrompt() != metaPromptMark("added")+"\nNew." {
				t.Fatalf("started with %q", req.GetPrompt())
			}
		})
	}
}

// Clearing a comparison that kept a meta prompt from being called reads what
// its argument completes with, in the folder picked meanwhile: a watch of the
// prompt runs at every change to the form it is a field of.
func TestNewSessionCompletesOnceComparisonCleared(t *testing.T) {
	prompts := []*protocol.MetaPromptInfo{{Name: "codexonly", Scope: "user", Mode: "prompt", Agents: []string{"codex"}, Args: []*protocol.MetaPromptArg{{Name: "file", Type: "file"}}}}
	_, _, l, p, _, _ := launchPromptsProbe(t, newSession{Agent: "codex", Project: "/work/a"}, prompts, promptOutput("no"))
	p.Text("//codexonly ")
	probeUntil(t, p, "the first folder's files asked for", func() bool { return l.Prompts.filesKey == "\x00/work/a" })
	signal.Set(l.Prompts.files, map[string][]fileCandidate{"": {{name: "a.go"}}})
	signal.Update(l.Form, func(f newSession) newSession { f.RaceTargets = []string{"claude"}; return f })
	l.setProject("/work/b")
	probeUntil(t, p, "the second folder's meta prompts listed", func() bool {
		return strings.HasSuffix(l.Prompts.cacheKey, "/work/b") && l.Prompts.loaded
	})
	p.Frame()
	signal.Update(l.Form, func(f newSession) newSession { f.RaceTargets = nil; return f })
	probeUntil(t, p, "the second folder's files asked for", func() bool { return l.Prompts.filesKey == "\x00/work/b" })
	if got := signal.Peek(l.Prompts.files); len(got) != 0 {
		t.Fatalf("completes with %v of the folder before", got)
	}
}

// An image pasted, or a file or folder dropped, while a meta prompt runs is
// taken as any other change is: it stops the run and says so.
func TestNewSessionTakesFilesWhileMetaPromptRuns(t *testing.T) {
	stopped := T("The meta prompt was stopped, as the new session was changed. Start it again.")
	file, folder := filepath.Join(t.TempDir(), "a.txt"), t.TempDir()
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		how   string
		give  func(m *model, id string, l *launchState)
		taken func(f newSession) bool
	}{
		{"paste", func(m *model, id string, l *launchState) { m.pasteOnLaunch(id, l, []byte("png")) },
			func(f newSession) bool { return len(f.Attached) == 1 && filepath.Dir(f.Attached[0]) == clipboardDir() }},
		{"file", func(m *model, id string, l *launchState) { m.dropOnLaunch(id, l, []string{file}) },
			func(f newSession) bool { return slices.Equal(f.Attached, []string{file}) }},
		{"folder", func(m *model, id string, l *launchState) { m.dropOnLaunch(id, l, []string{folder}) },
			func(f newSession) bool { return f.Project == folder }},
	} {
		t.Run(tc.how, func(t *testing.T) {
			m, id, l, p, runs, opened := launchPromptsProbe(t, newSession{Agent: "claude", Project: "/work/a", Prompt: "//automate"}, launchTestPrompts,
				func(*protocol.RunMetaPrompt) *protocol.MetaPromptEvent { return nil })
			isolateTemp(t)
			m.submitLaunch(id)
			probeUntil(t, p, "the meta prompt running", func() bool { return len(runs) == 1 })
			<-runs
			tc.give(m, id, l)
			probeUntil(t, p, "it taken", func() bool { return tc.taken(signal.Peek(l.Form)) })
			p.Frame()
			if signal.Peek(l.Prompts.running) || signal.Peek(l.Starting) || signal.Peek(l.Err) != stopped {
				t.Fatalf("running %v, starting %v, told %q", signal.Peek(l.Prompts.running), signal.Peek(l.Starting), signal.Peek(l.Err))
			}
			noneRun(t, p, runs, opened)
		})
	}
}

// A question withdrawn while its answer is under way does not come back when
// that fails: it would block others for a tab that is gone. A trust given is
// told, and runs nothing.
func TestNewSessionTrustWithdrawnWhileAnswered(t *testing.T) {
	for _, how := range []string{"trust fails", "trust given", "reload"} {
		t.Run(how, func(t *testing.T) {
			asked, answer := make(chan struct{}, 1), make(chan struct{})
			m, _ := fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
				if env.Type() != protocol.TypeRepoTrust {
					return false
				}
				asked <- struct{}{}
				<-answer
				if how == "trust fails" {
					_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "busy"})
				} else {
					_ = s.Send(protocol.TypeRepoTrustInfo, env.GetId(), &protocol.RepoTrustInfo{Files: []*protocol.TrustedFile{{Root: "/work/a", Path: "a.md"}}})
				}
				return true
			})
			p := probed(t, m)
			id, l := m.newLaunch(newSession{NodeID: "local", Agent: "claude"})
			ran := false
			m.askMetaPromptTrust(l.Prompts, "", "automate", &protocol.TrustedFile{Root: "/work/a", Path: "a.md"}, func() { ran = true })
			if how == "reload" {
				m.reloadRepoFile()
			} else {
				m.trustRepoFile()
			}
			<-asked
			m.closeLaunch(id)
			close(answer)
			probeUntil(t, p, "the answer taken", func() bool { return !signal.Peek(m.overlays.RepoTrust).Busy })
			if ask := signal.Peek(m.overlays.RepoTrust); ask.File != nil || ran {
				t.Fatalf("asks again of %v, ran %v", ask.File, ran)
			}
		})
	}
}

// A first message too long for a cloud session is told in the tab, also when
// a short call makes it and no files go with it.
func TestNewSessionCloudPromptTooLong(t *testing.T) {
	for _, tc := range []struct {
		made int
		sent bool
	}{
		{cloudFirstArgMax - len("--cloud=") - len(metaPromptMark("automate")+"\n"), true},
		{cloudFirstArgMax - len("--cloud=") - len(metaPromptMark("automate")+"\n") + 1, false},
	} {
		m, id, l, p, _, opened := launchPromptsProbe(t, newSession{Agent: agentcli.CloudAgent, Prompt: "//automate"}, launchTestPrompts, promptOutput(strings.Repeat("x", tc.made)))
		m.submitLaunch(id)
		if tc.sent {
			nextOpen(t, p, opened)
			continue
		}
		probeUntil(t, p, "the length told", func() bool { return signal.Peek(l.Err) != "" })
		if got := signal.Peek(l.Err); got != T("The first message is too long for a cloud session.") || signal.Peek(l.Starting) || signal.Peek(l.Form).Prompt != "//automate" {
			t.Errorf("told %q, starting %v, prompt %q", got, signal.Peek(l.Starting), signal.Peek(l.Form).Prompt)
		}
		noneOpened(t, opened)
	}
}

// A call to a meta prompt not listed, while a folder of them could not be
// read, may be to one in it: it is not sent as text, and is looked up again
// at the next try. Those listed still run.
func TestNewSessionKeepsCallWhenFolderNotRead(t *testing.T) {
	readErr := "open meta-prompts: permission denied"
	m, id, l, p, runs, opened := launchListsProbe(t, newSession{Agent: "claude", Prompt: "//hidden"},
		func(*protocol.ListMetaPrompts, func(proto.Message)) proto.Message {
			return &protocol.MetaPrompts{Items: launchTestPrompts, ReadError: readErr}
		}, promptOutput("Watch."))
	for range 2 {
		loads := l.Prompts.loads
		m.submitLaunch(id)
		probeUntil(t, p, "the folder told", func() bool { return signal.Peek(l.Err) != "" })
		if got := signal.Peek(l.Err); got != Tf("Could not read the meta prompts: %s", readErr) || l.Prompts.loads == loads {
			t.Fatalf("told %q after %d lists", got, l.Prompts.loads-loads)
		}
		noneRun(t, p, runs, opened)
	}
	signal.Update(l.Form, func(f newSession) newSession { f.Prompt = "//automate"; return f })
	m.submitLaunch(id)
	if req := nextOpen(t, p, opened); req.GetPrompt() != metaPromptMark("automate")+"\nWatch." {
		t.Fatalf("started with %q", req.GetPrompt())
	}
}

// A meta prompt edited since the list was read is called as it is now: one no
// longer for an agent compared runs nothing, and one put right runs.
func TestNewSessionCallsMetaPromptAsItIsNow(t *testing.T) {
	for _, tc := range []struct {
		name     string
		was, now *protocol.MetaPromptInfo
		aged     func(*metaPromptMenu)
		refused  string
	}{
		{"for fewer agents", &protocol.MetaPromptInfo{Name: "check", Scope: "user", Mode: "prompt"}, &protocol.MetaPromptInfo{Name: "check", Scope: "user", Mode: "prompt", Agents: []string{"claude"}}, (*metaPromptMenu).invalidate, Tf("//%s is not for %s", "check", "codex")},
		{"put right", &protocol.MetaPromptInfo{Name: "check", Scope: "user", Mode: "prompt", ParseError: "line 1"}, &protocol.MetaPromptInfo{Name: "check", Scope: "user", Mode: "prompt"}, func(menu *metaPromptMenu) { menu.read = time.Now().Add(-metaPromptsStale) }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var edited atomic.Bool
			f := newSession{Agent: "claude"}
			if tc.refused != "" {
				f.RaceTargets = []string{"codex"}
			}
			m, id, l, p, runs, opened := launchListsProbe(t, f, func(*protocol.ListMetaPrompts, func(proto.Message)) proto.Message {
				if edited.Load() {
					return &protocol.MetaPrompts{Items: []*protocol.MetaPromptInfo{tc.now}}
				}
				return &protocol.MetaPrompts{Items: []*protocol.MetaPromptInfo{tc.was}}
			}, promptOutput("Now."))
			p.Text("//check")
			probeUntil(t, p, "the meta prompts read", func() bool { return l.Prompts.loaded && !l.Prompts.loading })
			edited.Store(true)
			tc.aged(l.Prompts)
			m.submitLaunch(id)
			if tc.refused == "" {
				if req := nextOpen(t, p, opened); req.GetPrompt() != metaPromptMark("check")+"\nNow." {
					t.Fatalf("started with %q", req.GetPrompt())
				}
				return
			}
			probeUntil(t, p, "the call refused", shown(p, tc.refused))
			noneRun(t, p, runs, opened)
		})
	}
}
