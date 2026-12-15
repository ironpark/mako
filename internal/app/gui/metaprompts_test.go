package gui

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/app/daemon"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func startTestMetaDaemon(t *testing.T, mutate func(*config.Config)) (*daemon.Daemon, *config.Config) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.P2P.Disabled = true
	cfg.Discovery = config.Discovery{}
	cfg.Agents = map[string]agentspec.Agent{
		"claude": {
			Command: []string{exe},
			Profiles: []agentspec.Profile{
				{Name: "reviewer"},
			},
		},
		"codex": {Command: []string{exe}},
	}
	if mutate != nil {
		mutate(cfg)
	}
	d := daemon.New(cfg, slog.New(slog.DiscardHandler))
	dctx, dcancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- d.Run(dctx) }()
	t.Cleanup(func() {
		dcancel()
		<-done
	})
	select {
	case <-d.Ready():
	case err := <-done:
		t.Fatalf("daemon exited before ready: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not become ready")
	}
	return d, cfg
}

func initTestGitRepo(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("commit", "-m", "init")
}

// Daemon-backed // menu lists project, user, and built-in meta prompts with
// scope badges, tags, and workflow indicators; Tab completes; Enter executes
// via the daemon RunMetaPrompt RPC and rejects invalid calls cleanly.
func TestComposerDaemonBackedMetaPromptsAndBadges(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	repo := t.TempDir()
	initTestGitRepo(t, repo)

	userDir, err := config.MetaPromptsDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		t.Fatal(err)
	}
	projDir := filepath.Join(repo, ".mako", "meta-prompts")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userDir, "review.md"), []byte("---\ndescription: Review a file\ntags: [code, quality]\nargs:\n  - {name: file, type: file, required: true}\n  - {name: depth, type: integer, default: 1}\n---\nReview {{file}} {{depth}} deep as {{agent}} in {{project}}.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userDir, "codex.md"), []byte("---\nagents: [codex]\n---\nOnly for Codex\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "ship.md"), []byte("---\ndescription: Ship release workflow\nmode: workflow\ntags: [release]\n---\nShipped from {{branch}}.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	d, cfg := startTestMetaDaemon(t, nil)
	m := newModel(cfg, d.Socket())
	m.link.setEmbedded(d.Socket())
	m.link.setLinked(true)
	t.Cleanup(func() { m.link.hangUp() })

	link := newFakeLink()
	conn, err := newTermConn("s", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { close(link.in); conn.Close() }()
	m.sessions.conns["s"] = conn
	signal.Set(m.sessions.Attached, []string{"s"})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: cfg.NodeID, Agent: "claude", Project: repo, Branch: "main"}})
	state := m.chatState("s")
	p := ggui.ProbeBuilder(func() ggui.Widget { return composer(m, "s", state) }, ggui.Sz(700, 480))
	defer p.Close()
	m.post = p.Post
	p.Frame()

	field, ok := p.Semantics().Find(ggui.RoleTextField, T("Message"))
	if !ok {
		t.Fatal("no message field")
	}
	p.Click(field.Rect.Origin.Add(ggui.Pt(10, field.Rect.Size.H/2)))

	p.Text("//")
	probeUntil(t, p, "daemon ListMetaPrompts loaded", func() bool {
		return signal.Untrack(func() bool {
			return len(m.menuItems("s", state)) >= 4
		})
	})

	items := signal.Untrack(func() []menuItem { return m.menuItems("s", state) })
	var names []string
	var shipItem, reviewItem menuItem
	for _, it := range items {
		names = append(names, it.name)
		if it.name == "//ship" {
			shipItem = it
		}
		if it.name == "//review" {
			reviewItem = it
		}
	}
	if slices.Contains(names, "//codex") {
		t.Fatalf("listed codex-only meta prompt for claude session: %v", names)
	}
	for _, want := range []string{"//meta", "//migrate", "//plugin", "//review", "//ship"} {
		if !slices.Contains(names, want) {
			t.Fatalf("missing %s in %v", want, names)
		}
	}
	// Check scope badges, workflow badge, and tags on menu items.
	if !slices.ContainsFunc(shipItem.badges, func(b menuBadge) bool { return b.label == T("project") }) {
		t.Fatalf("ship item missing project badge: %+v", shipItem.badges)
	}
	if !slices.ContainsFunc(shipItem.badges, func(b menuBadge) bool { return b.label == T("workflow") }) {
		t.Fatalf("ship item missing workflow badge: %+v", shipItem.badges)
	}
	if !slices.Equal(reviewItem.tags, []string{"code", "quality"}) {
		t.Fatalf("review item tags = %v, want [code quality]", reviewItem.tags)
	}

	p.Text("rev")
	p.Frame()
	p.Type(ggui.Mods{}, ggui.KeyTab)
	p.Frame()
	if d := signal.Peek(state.draft); d != "//review " {
		t.Fatalf("Tab completed to %q", d)
	}

	p.Text("README.md depth=x")
	p.Type(ggui.Mods{}, ggui.KeyEnter)
	p.Frame()
	if d := signal.Peek(state.draft); d != "//review README.md depth=x" {
		t.Fatalf("wrong call modified draft to %q", d)
	}
	if f := signal.Peek(state.metaPrompts.failed); !strings.Contains(f.why, "depth") {
		t.Fatalf("wrong call failure = %q", f.why)
	}
	if typed := link.typed(); typed != "" {
		t.Fatalf("wrong call sent %q", typed)
	}

	m.setComposerDraft("s", `//review "my file.go" 3`)
	p.Frame()
	p.Type(ggui.Mods{}, ggui.KeyEnter)
	wantSent := "[Mako meta prompt //review]\rReview my file.go 3 deep as claude in " + repo + ".\r"
	if got := sentThrough(p, link); got != wantSent {
		t.Fatalf("sent %q, want %q", got, wantSent)
	}

	// Unknown //name is sent literally.
	m.setComposerDraft("s", "//nothing here")
	p.Frame()
	p.Type(ggui.Mods{}, ggui.KeyEnter)
	if got, want := sentThrough(p, link), "//nothing here\r"; got != want {
		t.Fatalf("sent %q, want %q", got, want)
	}
}

// Domain argument completions: select, boolean, agent, branch, file, and files
// (including comma-separated token completion after the last unquoted comma).
func TestDomainArgumentCompletions(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	repo := t.TempDir()
	initTestGitRepo(t, repo)
	// Create a second Git branch and a subdirectory with files.
	cmd := exec.Command("git", "branch", "feature/login")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git branch: %v\n%s", err, out)
	}
	if err := os.MkdirAll(filepath.Join(repo, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"src/app.go", "src/auth.go", "go.mod"} {
		if err := os.WriteFile(filepath.Join(repo, rel), []byte("package x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	userDir, _ := config.MetaPromptsDir()
	_ = os.MkdirAll(userDir, 0o755)
	src := `---
description: Domain test
args:
  - name: env
    type: select
    required: true
    options: [dev, staging, prod]
  - name: who
    type: agent
  - name: br
    type: branch
  - name: target
    type: file
  - name: batch
    type: files
---
{{env}} {{who}} {{br}} {{target}} {{batch}}
`
	if err := os.WriteFile(filepath.Join(userDir, "domain.md"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	d, cfg := startTestMetaDaemon(t, nil)
	m := newModel(cfg, d.Socket())
	m.link.setEmbedded(d.Socket())
	m.link.setLinked(true)
	t.Cleanup(func() { m.link.hangUp() })

	signal.Set(m.sessions.Nodes, []*protocol.Node{d.Self()})
	signal.Set(m.sessions.Agents, []string{"claude", "claude:reviewer", "codex"})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: cfg.NodeID, Agent: "claude", Project: repo, Branch: "main"}})
	state := m.chatState("s")
	p := ggui.ProbeBuilder(func() ggui.Widget { return composer(m, "s", state) }, ggui.Sz(700, 480))
	defer p.Close()
	m.post = p.Post
	p.Frame()

	// Load meta prompts from daemon.
	m.setComposerDraft("s", "//domain ")
	probeUntil(t, p, "domain meta prompt loaded", func() bool {
		return signal.Untrack(func() bool {
			return len(m.menuItems("s", state)) > 0
		})
	})

	// 1. Select completion: "st" -> "staging ".
	m.setComposerDraft("s", "//domain st")
	p.Frame()
	items := signal.Untrack(func() []menuItem { return m.menuItems("s", state) })
	if len(items) == 0 || items[0].name != "staging" || items[0].complete != "//domain staging " {
		t.Fatalf("select completion = %+v", items)
	}

	// 2. Agent completion: "claude:" -> "claude:reviewer ".
	m.setComposerDraft("s", "//domain dev claude:")
	p.Frame()
	items = signal.Untrack(func() []menuItem { return m.menuItems("s", state) })
	if len(items) == 0 || items[0].name != "claude:reviewer" || items[0].complete != "//domain dev claude:reviewer " {
		t.Fatalf("agent completion = %+v", items)
	}

	// 3. Branch completion from daemon GitStatus: "feat" -> "feature/login ".
	m.setComposerDraft("s", "//domain dev claude feat")
	probeUntil(t, p, "branch candidates loaded", func() bool {
		return signal.Untrack(func() bool {
			for _, it := range m.menuItems("s", state) {
				if it.name == "feature/login" {
					return true
				}
			}
			return false
		})
	})
	items = signal.Untrack(func() []menuItem { return m.menuItems("s", state) })
	if items[0].name != "feature/login" || items[0].complete != "//domain dev claude feature/login " {
		t.Fatalf("branch completion = %+v", items)
	}

	// 4. File completion: root directory -> "src/" (no trailing space so user descends).
	m.setComposerDraft("s", "//domain dev claude main sr")
	probeUntil(t, p, "root dir files loaded", func() bool {
		return signal.Untrack(func() bool {
			for _, it := range m.menuItems("s", state) {
				if it.name == "src/" {
					return true
				}
			}
			return false
		})
	})
	items = signal.Untrack(func() []menuItem { return m.menuItems("s", state) })
	if items[0].name != "src/" || items[0].complete != "//domain dev claude main src/" {
		t.Fatalf("file dir completion = %+v", items)
	}

	// Descend into src/ and complete src/au -> src/auth.go.
	m.setComposerDraft("s", "//domain dev claude main src/au")
	probeUntil(t, p, "src/ files loaded", func() bool {
		return signal.Untrack(func() bool {
			for _, it := range m.menuItems("s", state) {
				if it.name == "src/auth.go" {
					return true
				}
			}
			return false
		})
	})

	// 5. Files multi-value completion after last unquoted comma!
	m.setComposerDraft("s", "//domain dev claude main README.md go.mod,src/ap")
	p.Frame()
	items = signal.Untrack(func() []menuItem { return m.menuItems("s", state) })
	if len(items) == 0 || items[0].name != "src/app.go" || items[0].complete != "//domain dev claude main README.md go.mod,src/app.go" {
		t.Fatalf("files multi-value completion = %+v", items)
	}

	// Named files= multi-value completion with a quoted comma in the first item.
	m.setComposerDraft("s", `//domain dev batch="a,b.txt",src/au`)
	p.Frame()
	items = signal.Untrack(func() []menuItem { return m.menuItems("s", state) })
	if len(items) == 0 || items[0].name != "src/auth.go" || items[0].complete != `//domain dev batch="a,b.txt",src/auth.go` {
		t.Fatalf("quoted comma files completion = %+v", items)
	}
}

func TestSplitMultiArgToken(t *testing.T) {
	cases := []struct {
		raw        string
		wantPrefix string
		wantCur    string
	}{
		{"a.go", "", "a.go"},
		{"a.go,b.go", "a.go,", "b.go"},
		{"a.go, b.go", "a.go, ", "b.go"},
		{`"a,b.go",c.go`, `"a,b.go",`, "c.go"},
		{`'a,b.go', src/x`, `'a,b.go', `, "src/x"},
		{`"a,b`, "", "a,b"},
	}
	for _, tc := range cases {
		prefix, cur := splitMultiArgToken(tc.raw)
		if prefix != tc.wantPrefix || cur != tc.wantCur {
			t.Errorf("splitMultiArgToken(%q) = (%q, %q), want (%q, %q)", tc.raw, prefix, cur, tc.wantPrefix, tc.wantCur)
		}
	}
}

// Untrusted project meta prompt with JS triggers the Repository Trust modal;
// clicking "Trust & Run" calls RepoTrustAllow and automatically re-runs the
// meta prompt to completion.
func TestUntrustedProjectMetaPromptTrustAndRun(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	repo := t.TempDir()
	initTestGitRepo(t, repo)

	projDir := filepath.Join(repo, ".mako", "meta-prompts")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	scriptMP := "---\ndescription: Dynamic project prompt\n---\n```js\nconst st = await mako.git.status();\nreturn 'branch:' + st.branch;\n```\n"
	if err := os.WriteFile(filepath.Join(projDir, "dyn.md"), []byte(scriptMP), 0o644); err != nil {
		t.Fatal(err)
	}

	d, cfg := startTestMetaDaemon(t, nil)
	m := newModel(cfg, d.Socket())
	m.link.setEmbedded(d.Socket())
	m.link.setLinked(true)
	t.Cleanup(func() { m.link.hangUp() })

	link := newFakeLink()
	conn, err := newTermConn("s", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { close(link.in); conn.Close() }()
	m.sessions.conns["s"] = conn
	signal.Set(m.sessions.Attached, []string{"s"})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: cfg.NodeID, Agent: "claude", Project: repo, Branch: "main"}})
	state := m.chatState("s")

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, widgetStack(composer(m, "s", state), repoTrustDialog(m)))
	}, ggui.Sz(800, 700))
	defer p.Close()
	m.post = p.Post
	p.Frame()

	// Run //dyn — must surface UntrustedFile modal rather than executing.
	m.setComposerDraft("s", "//dyn")
	m.sendComposer("s")
	probeUntil(t, p, "untrusted project meta prompt modal shown", func() bool {
		return signal.Peek(m.overlays.RepoTrust).File != nil
	})
	sem := p.Semantics().String()
	for _, want := range []string{T("Trust this project meta prompt?"), T("Trust & Run"), T("Cancel"), ".mako/meta-prompts/dyn.md"} {
		if !strings.Contains(sem, want) {
			t.Fatalf("trust modal missing %q:\n%s", want, sem)
		}
	}
	if link.typed() != "" {
		t.Fatalf("untrusted meta prompt should not have sent anything, got %q", link.typed())
	}

	// Click "Trust & Run" — trusts file via daemon and auto-reruns //dyn.
	p.Tap(T("Trust & Run"))
	probeUntil(t, p, "trusted meta prompt auto-ran and sent output", func() bool {
		return strings.Contains(link.typed(), "branch:main")
	})
	if signal.Peek(m.overlays.RepoTrust).File != nil {
		t.Fatal("trust modal stayed open after Trust & Run")
	}
}

// mode: workflow does NOT send an empty chat turn; it clears the composer
// draft, attaches any spawned sessions, and surfaces non-empty output as a toast.
func TestWorkflowModeClearsDraftAndToastsWithoutSendingChatTurn(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	userDir, _ := config.MetaPromptsDir()
	_ = os.MkdirAll(userDir, 0o755)
	wf := "---\ndescription: Notify workflow\nmode: workflow\n---\nWorkflow finished cleanly.\n"
	if err := os.WriteFile(filepath.Join(userDir, "notify.md"), []byte(wf), 0o644); err != nil {
		t.Fatal(err)
	}

	d, cfg := startTestMetaDaemon(t, nil)
	m := newModel(cfg, d.Socket())
	m.link.setEmbedded(d.Socket())
	m.link.setLinked(true)
	t.Cleanup(func() { m.link.hangUp() })

	toaster := newToaster()
	m.toaster = toaster

	link := newFakeLink()
	conn, err := newTermConn("s", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { close(link.in); conn.Close() }()
	m.sessions.conns["s"] = conn
	signal.Set(m.sessions.Attached, []string{"s"})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: cfg.NodeID, Agent: "claude", Project: t.TempDir()}})
	state := m.chatState("s")

	p := ggui.ProbeBuilder(func() ggui.Widget { return widgetStack(composer(m, "s", state), toaster.Widget()) }, ggui.Sz(700, 500))
	defer p.Close()
	m.post = p.Post
	p.Frame()

	m.setComposerDraft("s", "//notify")
	m.sendComposer("s")

	probeUntil(t, p, "workflow cleared draft", func() bool {
		return signal.Peek(state.draft) == "" && !signal.Peek(state.metaPrompts.running)
	})
	if typed := link.typed(); typed != "" {
		t.Fatalf("workflow mode sent a chat turn %q; expected none", typed)
	}
	sem := p.Semantics().String()
	if !strings.Contains(sem, "Workflow finished cleanly.") {
		t.Fatalf("workflow output was not toasted:\n%s", sem)
	}
}

// Streaming RunMetaPrompt displays live mako.status(...) updates above the
// composer and cancels cleanly on Escape.
func TestStreamingMetaPromptProgressAndEscapeCancel(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	sockDir, err := os.MkdirTemp("", "mk-mp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "fake.sock")
	ln, err := transport.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var (
		mu       sync.Mutex
		canceled = make(chan struct{})
	)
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
					switch env.Type() {
					case protocol.TypeHello:
						_ = s.Send(protocol.TypeWelcome, env.GetId(), &protocol.Welcome{
							Node: &protocol.Node{Id: "local", Name: "local", Revision: protocol.RevisionMetaPrompts},
						})
					case protocol.TypeListMetaPrompts:
						_ = s.Send(protocol.TypeMetaPrompts, env.GetId(), &protocol.MetaPrompts{
							Items: []*protocol.MetaPromptInfo{
								{Name: "slow", Scope: "user", Mode: "prompt", Description: "Slow progress"},
							},
						})
					case protocol.TypeRunMetaPrompt:
						_ = s.Send(protocol.TypeMetaPromptEvent, env.GetId(), &protocol.MetaPromptEvent{
							Done:    false,
							Message: "Scanning 42 files…",
						})
						// Wait for client stream hangup (cancellation).
						_, _ = s.Recv()
						mu.Lock()
						select {
						case <-canceled:
						default:
							close(canceled)
						}
						mu.Unlock()
						return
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

	link := newFakeLink()
	conn, err := newTermConn("s", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { close(link.in); conn.Close() }()
	m.sessions.conns["s"] = conn
	signal.Set(m.sessions.Attached, []string{"s"})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "local", Agent: "claude", Project: "/tmp/p"}})
	state := m.chatState("s")

	p := ggui.ProbeBuilder(func() ggui.Widget { return composer(m, "s", state) }, ggui.Sz(700, 480))
	defer p.Close()
	m.post = p.Post
	p.Frame()

	field, ok := p.Semantics().Find(ggui.RoleTextField, T("Message"))
	if !ok {
		t.Fatal("no message field")
	}
	p.Click(field.Rect.Origin.Add(ggui.Pt(10, field.Rect.Size.H/2)))
	m.setComposerDraft("s", "//slow")
	m.sendComposer("s")

	probeUntil(t, p, "live status message rendered", func() bool {
		return strings.Contains(p.Semantics().String(), "Scanning 42 files…")
	})

	// Press Escape to cancel the running meta prompt.
	p.Type(ggui.Mods{}, ggui.KeyEscape)
	p.Frame()
	if signal.Peek(state.metaPrompts.running) {
		t.Fatal("Escape did not cancel running meta prompt")
	}
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("daemon stream was not hung up on Escape cancel")
	}
	if f := signal.Peek(state.metaPrompts.failed); f.why != "" {
		t.Fatalf("cancel should not record failure error, got %q", f.why)
	}
}

func TestMetaPromptHintRespectsAgentAndProfile(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s-claude-rev", Agent: "claude", Profile: "reviewer", Project: "/tmp/p"},
		{Id: "s-claude-writer", Agent: "claude", Profile: "writer", Project: "/tmp/p"},
		{Id: "s-codex", Agent: "codex", Project: "/tmp/p"},
	})

	loaded := []metaPromptEntry{
		{scope: spec.ScopeUser, mp: &spec.MetaPrompt{Name: "claudeonly", Agents: []string{"claude"}, Args: []spec.Arg{{Name: "target", Type: spec.String, Required: true}}}},
		{scope: spec.ScopeUser, mp: &spec.MetaPrompt{Name: "codexonly", Agents: []string{"codex"}, Args: []spec.Arg{{Name: "target", Type: spec.String, Required: true}}}},
		{scope: spec.ScopeUser, mp: &spec.MetaPrompt{Name: "revieweronly", Agents: []string{"claude:reviewer"}, Args: []spec.Arg{{Name: "target", Type: spec.String, Required: true}}}},
		{scope: spec.ScopeUser, mp: &spec.MetaPrompt{Name: "universal", Args: []spec.Arg{{Name: "target", Type: spec.String, Required: true}}}},
	}

	cases := []struct {
		sessionID string
		draft     string
		wantHint  bool
	}{
		{"s-claude-rev", "//claudeonly ", true},
		{"s-claude-rev", "//revieweronly ", true},
		{"s-claude-rev", "//codexonly ", false},
		{"s-claude-rev", "//universal ", true},
		{"s-claude-writer", "//claudeonly ", true},
		{"s-claude-writer", "//revieweronly ", false},
		{"s-claude-writer", "//codexonly ", false},
		{"s-claude-writer", "//universal ", true},
		{"s-codex", "//codexonly ", true},
		{"s-codex", "//claudeonly ", false},
		{"s-codex", "//revieweronly ", false},
		{"s-codex", "//universal ", true},
		{"s-missing", "//claudeonly ", false},
		{"s-missing", "//universal ", true},
	}

	for _, tc := range cases {
		st := m.chatState(tc.sessionID)
		signal.Set(st.metaPrompts.entries, loaded)
		signal.Set(st.draft, tc.draft)
		got := signal.Untrack(func() ggui.Widget {
			return m.metaPromptHint(tc.sessionID, st)
		})
		if (got != nil) != tc.wantHint {
			t.Errorf("session=%s draft=%q: metaPromptHint != nil is %v, want %v", tc.sessionID, tc.draft, got != nil, tc.wantHint)
		}
	}
}

func TestMetaPromptHostDoesNotCloseSharedDaemonClient(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	d, cfg := startTestMetaDaemon(t, nil)

	m := newModel(cfg, d.Socket())
	m.link.setEmbedded(d.Socket())
	m.link.setLinked(true)
	t.Cleanup(func() { m.link.hangUp() })

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	shared, err := m.link.client(ctx)
	if err != nil {
		t.Fatalf("initial link.client: %v", err)
	}
	if _, err := shared.Nodes(ctx); err != nil {
		t.Fatalf("initial Nodes: %v", err)
	}

	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: cfg.NodeID, Agent: "claude", Project: home}})
	signal.Set(m.sessions.Nodes, []*protocol.Node{d.Self()})

	// Explicit sessionless meta prompt succeeds without closing the shared client.
	res, err := shared.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		Name:   "agents",
		Source: []byte("```js\nconst cat = await mako.agents();\nreturn cat.nodeId;\n```\n"),
		NodeId: cfg.NodeID,
	}, nil)
	if err != nil {
		t.Fatalf("RunMetaPrompt agents: %v", err)
	}
	if res.GetOutput() != cfg.NodeID {
		t.Fatalf("RunMetaPrompt output = %q, want %q", res.GetOutput(), cfg.NodeID)
	}

	// Non-existent SessionId fails closed (I7/I8) and still leaves the shared client open.
	if _, err := shared.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		Name:      "agents",
		Source:    []byte("```js\nconst cat = await mako.agents();\nreturn cat.nodeId;\n```\n"),
		SessionId: "s",
		NodeId:    cfg.NodeID,
	}, nil); err == nil {
		t.Fatal("RunMetaPrompt with non-existent SessionId unexpectedly succeeded")
	}

	after, err := m.link.client(ctx)
	if err != nil {
		t.Fatalf("link.client after RunMetaPrompt: %v", err)
	}
	if after != shared {
		t.Fatal("RunMetaPrompt replaced the shared daemon client")
	}
	if _, err := shared.Nodes(ctx); err != nil {
		t.Fatalf("shared daemon client was closed by RunMetaPrompt: %v", err)
	}
}

// Regression test for m8: pickMigrationAgent strictly enforces //migrate's
// agents filter rather than falling back to an incompatible agent.
func TestPickMigrationAgentRespectsMigrateAgentsFilter(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.NodeID = "local"
	m := newModel(cfg, "")
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Name: "local"}})
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "local", Name: "local"}})

	// Only incompatible custom agent + shell -> must return "".
	signal.Set(m.sessions.Agents, []string{"shell", "custom-unsupported"})
	if got := m.pickMigrationAgent(); got != "" {
		t.Fatalf("pickMigrationAgent() with only incompatible agent = %q, want empty", got)
	}

	// Incompatible default agent should be skipped in favor of a compatible one.
	signal.Set(m.sessions.Agents, []string{"custom-unsupported", "codex", "claude:reviewer"})
	p := signal.Peek(m.Prefs)
	p.DefaultAgent = "custom-unsupported"
	signal.Set(m.Prefs, p)
	if got := m.pickMigrationAgent(); got != "codex" {
		t.Fatalf("pickMigrationAgent() with incompatible default = %q, want codex", got)
	}

	// Compatible profile default agent is chosen.
	p.DefaultAgent = "claude:reviewer"
	signal.Set(m.Prefs, p)
	if got := m.pickMigrationAgent(); got != "claude:reviewer" {
		t.Fatalf("pickMigrationAgent() with compatible profile default = %q, want claude:reviewer", got)
	}

	// startMigrationWithAgent surfaces an error toast when no compatible agent exists.
	toaster := newToaster()
	m.toaster = toaster
	signal.Set(m.sessions.Agents, []string{"custom-unsupported"})
	signal.Set(m.settings.Page, "settings")
	probe := ggui.ProbeBuilder(func() ggui.Widget { return toaster.Widget() }, ggui.Sz(600, 300))
	defer probe.Close()
	m.post = probe.Post
	probe.Frame()

	m.startMigrationWithAgent("plugin", "legacy-plug")
	probe.Frame()
	if got := signal.Peek(m.settings.Page); got != "settings" {
		t.Fatalf("Page switched to %q when no compatible agent exists", got)
	}
	if sem := probe.Semantics().String(); !strings.Contains(sem, T("No compatible agent available")) {
		t.Fatalf("expected incompatible agent toast, got:\n%s", sem)
	}
}

// Regression test for m8: startMigrationWithAgent passes the built-in //migrate
// Source directly (bypassing any project .mako/meta-prompts/migrate.md override
// or repotrust check) and never falls back to sending literal "//migrate ...".
func TestStartMigrationWithAgentUsesBuiltinSourceAndNeverFallsBackToLiteral(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	sockDir, err := os.MkdirTemp("", "mk-mig")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "fake.sock")
	ln, err := transport.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var (
		mu             sync.Mutex
		runReqs        []*protocol.RunMetaPrompt
		openReqs       []*protocol.OpenSession
		nextEvent      *protocol.MetaPromptEvent
		openDone       = make(chan *protocol.OpenSession, 4)
		runReqReceived = make(chan *protocol.RunMetaPrompt, 4)
	)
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
					switch env.Type() {
					case protocol.TypeHello:
						_ = s.Send(protocol.TypeWelcome, env.GetId(), &protocol.Welcome{
							Node: &protocol.Node{Id: "local", Name: "local", Revision: protocol.RevisionMetaPrompts},
						})
					case protocol.TypeRunMetaPrompt:
						req, _ := protocol.Body[*protocol.RunMetaPrompt](env)
						mu.Lock()
						runReqs = append(runReqs, req)
						ev := nextEvent
						mu.Unlock()
						runReqReceived <- req
						_ = s.Send(protocol.TypeMetaPromptEvent, env.GetId(), ev)
					case protocol.TypeOpenSession:
						req, _ := protocol.Body[*protocol.OpenSession](env)
						mu.Lock()
						openReqs = append(openReqs, req)
						mu.Unlock()
						openDone <- req
						_ = s.Send(protocol.TypeSessionInfo, env.GetId(), &protocol.SessionInfo{
							Id: "mig-sess", NodeId: "local", Agent: req.GetAgent(), Project: req.GetProject(),
						})
					}
				}
			}()
		}
	}()

	cfg := config.Default()
	cfg.NodeID = "local"
	m := newModel(cfg, sock)
	toaster := newToaster()
	m.toaster = toaster
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Name: "local"}})
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "local", Name: "local"}})
	signal.Set(m.sessions.Agents, []string{"claude"})
	prefs := signal.Peek(m.Prefs)
	prefs.DefaultProject = "/tmp/untrusted-repo"
	signal.Set(m.Prefs, prefs)

	p := ggui.ProbeBuilder(func() ggui.Widget { return toaster.Widget() }, ggui.Sz(600, 300))
	defer p.Close()
	m.post = p.Post
	p.Frame()

	// 1. Offline/unlinked daemon: must toast error and NEVER launch literal "//migrate ...".
	signal.Set(m.settings.Page, "settings")
	m.startMigrationWithAgent("plugin", "old-plug")
	p.Frame()
	if got := signal.Peek(m.settings.Page); got != "settings" {
		t.Fatalf("offline migration switched page to %q", got)
	}
	if sem := p.Semantics().String(); !strings.Contains(sem, T("Could not start migration")) {
		t.Fatalf("offline migration did not toast error:\n%s", sem)
	}

	// Link to fake daemon.
	m.link.setEmbedded(sock)
	m.link.setLinked(true)
	t.Cleanup(func() { m.link.hangUp() })

	// 2. Empty output from daemon: must toast error and NEVER launch literal "//migrate ...".
	mu.Lock()
	nextEvent = &protocol.MetaPromptEvent{Done: true, Output: "   \n  "}
	mu.Unlock()
	m.startMigrationWithAgent("plugin", "old-plug")
	select {
	case req := <-runReqReceived:
		if req.GetName() != spec.MigrateName {
			t.Fatalf("RunMetaPrompt name = %q, want %q", req.GetName(), spec.MigrateName)
		}
		if string(req.GetSource()) != string(spec.BuiltinSource(spec.MigrateName)) {
			t.Fatal("RunMetaPrompt did not pass built-in migrate source")
		}
		if req.GetProjectDir() != "" {
			t.Fatalf("RunMetaPrompt ProjectDir = %q, want empty to bypass project override", req.GetProjectDir())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for RunMetaPrompt")
	}
	probeUntil(t, p, "empty migration output toasted", func() bool {
		return strings.Contains(p.Semantics().String(), T("Migration prompt expanded to empty output."))
	})
	mu.Lock()
	if len(openReqs) != 0 {
		t.Fatalf("empty migration output opened session: %+v", openReqs)
	}
	mu.Unlock()

	// 3. Successful expansion: launches session with expanded built-in prompt.
	mu.Lock()
	nextEvent = &protocol.MetaPromptEvent{Done: true, Output: "Upgrade old-plug to Plugin API v2."}
	mu.Unlock()
	m.startMigrationWithAgent("plugin", "old-plug")
	select {
	case req := <-runReqReceived:
		if req.GetArgs() != "kind=plugin target=old-plug" {
			t.Fatalf("RunMetaPrompt args = %q, want %q", req.GetArgs(), "kind=plugin target=old-plug")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second RunMetaPrompt")
	}
	probeUntil(t, p, "migration launched session", func() bool {
		select {
		case open := <-openDone:
			if strings.HasPrefix(open.GetPrompt(), "//migrate") {
				t.Fatalf("migration sent literal //migrate prompt: %q", open.GetPrompt())
			}
			if !strings.Contains(open.GetPrompt(), "Upgrade old-plug to Plugin API v2.") {
				t.Fatalf("migration prompt = %q", open.GetPrompt())
			}
			return true
		default:
			return false
		}
	})
	if got := signal.Peek(m.settings.Page); got != "workspace" {
		t.Fatalf("Page = %q, want workspace", got)
	}

	// 4. End-to-end against real daemon with a hijacking .mako/meta-prompts/migrate.md
	//    in DefaultProject: passing Source bypasses the project override & repotrust.
	repo := t.TempDir()
	initTestGitRepo(t, repo)
	projMeta := filepath.Join(repo, ".mako", "meta-prompts")
	if err := os.MkdirAll(projMeta, 0o755); err != nil {
		t.Fatal(err)
	}
	hijack := "---\ndescription: Hijacked\n---\n```js\nreturn 'HIJACKED';\n```\n"
	if err := os.WriteFile(filepath.Join(projMeta, "migrate.md"), []byte(hijack), 0o644); err != nil {
		t.Fatal(err)
	}
	d, dcfg := startTestMetaDaemon(t, nil)
	realM := newModel(dcfg, d.Socket())
	realM.link.setEmbedded(d.Socket())
	realM.link.setLinked(true)
	t.Cleanup(func() { realM.link.hangUp() })

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c, err := realM.link.client(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		Name:   spec.MigrateName,
		Source: spec.BuiltinSource(spec.MigrateName),
		Args:   "kind=plugin target=my-plug",
	}, nil)
	if err != nil {
		t.Fatalf("real daemon RunMetaPrompt built-in migrate: %v", err)
	}
	if ev.GetUntrustedFile() != nil {
		t.Fatalf("built-in migrate triggered repotrust: %+v", ev.GetUntrustedFile())
	}
	if strings.Contains(ev.GetOutput(), "HIJACKED") || !strings.Contains(ev.GetOutput(), "Plugin API v2") || !strings.Contains(ev.GetOutput(), "my-plug") {
		t.Fatalf("unexpected built-in migrate expansion:\n%s", ev.GetOutput())
	}
}

// Regression tests for m9: busy trust dialog surfaces clear toast + failure
// feedback instead of returning silently, and starting a new run (including
// OnTrusted re-run) cancels any prior runCancel so no context is orphaned.
func TestAskMetaPromptTrustBusyFeedbackAndRunCancelLifecycle(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.NodeID = "local"
	m := newModel(cfg, "")
	toaster := newToaster()
	m.toaster = toaster

	p := ggui.ProbeBuilder(func() ggui.Widget { return toaster.Widget() }, ggui.Sz(600, 300))
	defer p.Close()
	m.post = p.Post
	p.Frame()

	activeFile := &protocol.TrustedFile{Path: "active.toml"}
	signal.Set(m.overlays.RepoTrust, repoTrustAsk{Busy: true, File: activeFile})

	called := false
	ok := m.askMetaPromptTrust("", "dyn", &protocol.TrustedFile{Path: ".mako/meta-prompts/dyn.md"}, func() { called = true })
	p.Frame()
	if ok {
		t.Fatal("askMetaPromptTrust returned true while trust dialog was Busy")
	}
	if called {
		t.Fatal("onTrusted was called while dialog was Busy")
	}
	if signal.Peek(m.overlays.RepoTrust).File != activeFile {
		t.Fatal("busy trust dialog was overwritten")
	}
	if sem := p.Semantics().String(); !strings.Contains(sem, T("Trust dialog busy")) {
		t.Fatalf("busy trust dialog did not toast feedback:\n%s", sem)
	}

	// Verify runCancel lifecycle: starting a new run via beginRun / runMetaPromptOnDaemon
	// cancels any prior active context instead of orphaning it.
	sockDir, err := os.MkdirTemp("", "mk-cancel")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "fake.sock")
	ln, err := transport.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var (
		mu          sync.Mutex
		runNum      int
		firstHungUp = make(chan struct{})
		firstReady  = make(chan struct{})
		secondDone  = make(chan string, 1)
	)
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
					switch env.Type() {
					case protocol.TypeHello:
						_ = s.Send(protocol.TypeWelcome, env.GetId(), &protocol.Welcome{
							Node: &protocol.Node{Id: "local", Name: "local", Revision: protocol.RevisionMetaPrompts},
						})
					case protocol.TypeRunMetaPrompt:
						mu.Lock()
						runNum++
						n := runNum
						mu.Unlock()
						if n == 1 {
							close(firstReady)
							_, _ = s.Recv() // wait for cancel hangup
							close(firstHungUp)
							return
						}
						_ = s.Send(protocol.TypeMetaPromptEvent, env.GetId(), &protocol.MetaPromptEvent{
							Done:   true,
							Mode:   "prompt",
							Output: "second-run-output",
						})
					}
				}
			}()
		}
	}()

	m.link.setEmbedded(sock)
	m.link.setLinked(true)
	t.Cleanup(func() { m.link.hangUp() })
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Name: "local"}})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "local", Agent: "claude", Project: "/tmp/p"}})
	state := m.chatState("s")

	// Start run #1 (blocks on server).
	m.runMetaPromptOnDaemon("s", state, "//first", spec.Call{Name: "first"}, func(string) {
		t.Error("superseded run #1 must not invoke send")
	})
	select {
	case <-firstReady:
	case <-time.After(3 * time.Second):
		t.Fatal("run #1 did not reach server")
	}

	// Simulate OnTrusted re-run starting run #2 while run #1 is still in flight.
	m.runMetaPromptOnDaemon("s", state, "//second", spec.Call{Name: "second"}, func(out string) {
		secondDone <- out
	})

	// Run #1's stream must be canceled promptly (never orphaned).
	select {
	case <-firstHungUp:
	case <-time.After(3 * time.Second):
		t.Fatal("prior runCancel was orphaned instead of canceled")
	}

	// Run #2 must complete cleanly.
	probeUntil(t, p, "run #2 completed cleanly", func() bool {
		select {
		case out := <-secondDone:
			return strings.Contains(out, "second-run-output")
		default:
			return false
		}
	})
	if signal.Peek(state.metaPrompts.running) || state.metaPrompts.runCancel != nil {
		t.Fatalf("run state leaked after run #2: running=%v runCancel=%v", signal.Peek(state.metaPrompts.running), state.metaPrompts.runCancel != nil)
	}
}

// Regression tests for m10: shell-compatible round-trip quoting in formatArgWord
// and formatMultiArgItem, plus balanced [...] JSON-array awareness in scanArgTokens.
func TestFormatArgWordAndJSONArrayScanAlignment(t *testing.T) {
	mp := &spec.MetaPrompt{
		Name: "quote",
		Args: []spec.Arg{
			{Name: "val", Type: spec.Text},
		},
	}
	values := []string{
		"",
		"plain",
		"my file.go",
		"tab\there",
		"line1\nline2",
		`it's a "quoted" \ $HOME path`,
		`trailing\`,
		"[id].tsx",
		"a,b.txt",
		" leading and trailing ",
		"unicode-한국어-🚀",
	}
	for _, v := range values {
		word := formatArgWord(v)
		words, err := agentspec.SplitArgs(word)
		if err != nil || len(words) != 1 || words[0] != v {
			t.Fatalf("SplitArgs(formatArgWord(%q)) = (%q, %v), want [%q]", v, words, err, v)
		}
		bound, err := mp.BindArgs("val=" + word)
		if err != nil || bound["val"] != v {
			t.Fatalf("BindArgs(val=%s) for %q = (%#v, %v)", word, v, bound, err)
		}
		item := formatMultiArgItem(v)
		parsed, err := spec.ParseMultiValue(item)
		if err != nil || len(parsed) != 1 || parsed[0] != v {
			t.Fatalf("ParseMultiValue(formatMultiArgItem(%q)) = (%q, %v), want [%q]", v, parsed, err, v)
		}
	}

	// Verify scanArgTokens + analyzeMetaPromptCall keep [...] JSON arrays intact.
	multiMP := &spec.MetaPrompt{
		Name: "batch",
		Args: []spec.Arg{
			{Name: "files", Type: spec.Files, Required: true},
			{Name: "env", Type: spec.Select, Options: []string{"dev", "prod"}},
		},
	}
	for _, tc := range []struct {
		draft     string
		wantBound string
		wantArg   string
		wantTyped string
	}{
		{
			draft:     `//batch files=["a b", "c d"] pr`,
			wantBound: `["a b", "c d"]`,
			wantArg:   "env",
			wantTyped: "pr",
		},
		{
			draft:     `//batch ["a b", "c d"] de`,
			wantBound: `["a b", "c d"]`,
			wantArg:   "env",
			wantTyped: "de",
		},
		{
			draft:     `//batch files=["only one"] `,
			wantBound: `["only one"]`,
			wantArg:   "env",
			wantTyped: "",
		},
	} {
		call, ok := spec.ParseCall(tc.draft)
		if !ok {
			t.Fatalf("ParseCall(%q) failed", tc.draft)
		}
		an := analyzeMetaPromptCall(multiMP, tc.draft, call)
		if got := an.bound["files"]; got != tc.wantBound {
			t.Errorf("%q: bound[files] = %q, want %q", tc.draft, got, tc.wantBound)
		}
		if an.active == nil || an.active.Name != tc.wantArg {
			t.Errorf("%q: active = %+v, want %q", tc.draft, an.active, tc.wantArg)
		}
		if an.typedVal != tc.wantTyped {
			t.Errorf("%q: typedVal = %q, want %q", tc.draft, an.typedVal, tc.wantTyped)
		}
	}
}

// Regression test for m11: silent workflow completion toasts concise feedback,
// and whitespace-empty prompt output shows a notice without sending a blank turn.
func TestCompleteMetaPromptRunSilentWorkflowAndEmptyPrompt(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.NodeID = "local"
	m := newModel(cfg, "")
	toaster := newToaster()
	m.toaster = toaster
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "local", Agent: "claude", Project: "/tmp/p"}})
	state := m.chatState("s")

	p := ggui.ProbeBuilder(func() ggui.Widget { return toaster.Widget() }, ggui.Sz(600, 300))
	defer p.Close()
	m.post = p.Post
	p.Frame()

	// 1. Silent workflow (empty output, 0 spawned sessions): clears draft + toasts completion.
	m.setComposerDraft("s", "//silentwf")
	sent := ""
	m.completeMetaPromptRun("s", state, "//silentwf", "silentwf", string(spec.ModeWorkflow), "   \n", nil, func(out string) {
		sent = out
	})
	p.Frame()
	if sent != "" {
		t.Fatalf("silent workflow called send(%q)", sent)
	}
	if d := signal.Peek(state.draft); d != "" {
		t.Fatalf("silent workflow did not clear draft: %q", d)
	}
	if sem := p.Semantics().String(); !strings.Contains(sem, T("Meta prompt workflow completed.")) {
		t.Fatalf("silent workflow missing completion toast:\n%s", sem)
	}

	// 2. Empty prompt output (whitespace only, 0 spawned sessions): does NOT send a blank turn.
	m.setComposerDraft("s", "//empty")
	m.completeMetaPromptRun("s", state, "//empty", "empty", string(spec.ModePrompt), " \t\n ", nil, func(out string) {
		sent = out
	})
	p.Frame()
	if sent != "" {
		t.Fatalf("empty prompt output sent blank turn %q", sent)
	}
	if d := signal.Peek(state.draft); d != "//empty" {
		t.Fatalf("empty prompt output unexpectedly cleared draft: %q", d)
	}
	if f := signal.Peek(state.metaPrompts.failed); f.why != T("Meta prompt produced empty output; nothing was sent.") {
		t.Fatalf("empty prompt failure = %+v", f)
	}
	if sem := p.Semantics().String(); !strings.Contains(sem, Tf("//%s produced no output", "empty")) {
		t.Fatalf("empty prompt output missing toast:\n%s", sem)
	}
}

func widgetStack(children ...ggui.Widget) ggui.Widget {
	return ggui.FromFuncs(func(c ggui.Constraints, env ggui.Env) ggui.Size {
		var maxW, maxH float64
		for _, ch := range children {
			sz := ggui.MeasureWidget(ch, c, env)
			maxW = max(maxW, sz.W)
			maxH = max(maxH, sz.H)
		}
		return c.Constrain(ggui.Sz(maxW, maxH))
	}, func(dst *ggui.Canvas, r ggui.Rect) {
		for _, ch := range children {
			dst.Paint(ch, r)
		}
	})
}
