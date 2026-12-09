package daemon

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/lifecycle"
	"github.com/ironpark/mako/internal/app/daemon/acpbridge"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/plugin/builtin"
	"github.com/ironpark/mako/internal/sys/repotrust"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func requirePluginError(t *testing.T, err error, code plugin.ErrorCode) {
	t.Helper()
	if e, ok := errors.AsType[*plugin.HostError](err); !ok || e.Code != code {
		t.Fatalf("got %v, want plugin HostError %s", err, code)
	}
}

// A plugin's message is headed as the plugin's, never a session's, the
// window's or mako's; the agents it starts are saved with it as their
// parent, and it stops those alone.
func TestPluginAgentsGoThroughTheAgentsPaths(t *testing.T) {
	d, s := projectMCPDaemon(t)
	a := pluginAgents{d}
	if _, err := a.Send("ci", s.ID(), "the build is red"); err != nil {
		t.Fatal(err)
	}
	inbox, _ := d.projectAgents.messages.pending(s.ID())
	if len(inbox) != 1 || inbox[0].From != "plugin:ci" {
		t.Fatalf("inbox %+v", inbox)
	}
	prompt := d.agentPrompt(inbox)
	if !strings.Contains(prompt, "from the plugin ci: code the user installed") || strings.Contains(prompt, "from session") || !strings.Contains(prompt, "the build is red") {
		t.Fatalf("the agent is given %q", prompt)
	}
	_, err := a.Send("ci", "nobody", "x")
	requirePluginError(t, err, plugin.ErrNotFound)
	child, err := a.Start(t.Context(), "ci", plugin.AgentStart{Agent: "claude", Root: t.TempDir(), Prompt: "look at the build", Name: "CI fixer"})
	if err != nil {
		t.Fatal(err)
	}
	parent := mustTestRecord(t, d, child).Def.ParentID
	if parent != "plugin:ci" {
		t.Fatalf("the agent's parent is %q", parent)
	}
	if n := a.Running("ci"); n != 1 {
		t.Fatalf("running %d", n)
	}
	if a.Running("other") != 0 {
		t.Fatal("another plugin counts the agent")
	}
	requirePluginError(t, a.Stop("other", child), plugin.ErrPermissionDenied)
	if err := a.Stop("ci", s.ID()); err == nil {
		t.Fatal("the plugin stopped a session it did not start")
	}
	if err := a.Stop("ci", child); err != nil {
		t.Fatal(err)
	}
	if n := a.Running("ci"); n != 0 {
		t.Fatalf("running %d after the stop", n)
	}
	requirePluginError(t, a.Stop("ci", "missing"), plugin.ErrNotFound)
	d.projectAgents.peer(s.ID()).cancel()
	_, err = a.Send("ci", s.ID(), "x")
	requirePluginError(t, err, plugin.ErrInvalidArgument)

	d.agentFile.mu.Lock()
	d.agentFile.agents["shell"] = agentspec.Agent{Command: []string{"sh"}}
	d.agentFile.mu.Unlock()
	for _, tc := range []struct {
		agent, profile, branch string
		code                   plugin.ErrorCode
	}{
		{"nope", "", "", plugin.ErrNotFound}, {"claude", "missing", "", plugin.ErrNotFound},
		{"claude", "", "other-branch", plugin.ErrInvalidArgument}, {"shell", "", "", plugin.ErrInvalidArgument},
	} {
		_, err := a.Start(t.Context(), "ci", plugin.AgentStart{Agent: tc.agent, Profile: tc.profile, Root: t.TempDir(), ExpectedBranch: tc.branch, Prompt: "test"})
		requirePluginError(t, err, tc.code)
	}
}

// An agent a plugin starts with NoYolo asks before it acts, whatever its
// agent's settings say; one started without it keeps them.
func TestPluginAgentsStartWithoutYolo(t *testing.T) {
	d, _ := projectMCPDaemon(t)
	d.agentFile.mu.Lock()
	claude := d.agentFile.agents["claude"]
	claude.Yolo = true
	d.agentFile.agents["claude"] = claude
	d.agentFile.mu.Unlock()
	a := pluginAgents{d}
	yolo := func(noYolo bool) bool {
		t.Helper()
		id, err := a.Start(t.Context(), "ci", plugin.AgentStart{Agent: "claude", Root: t.TempDir(), Prompt: "x", NoYolo: noYolo})
		if err != nil {
			t.Fatal(err)
		}
		s, ok := d.sessions.get(id)
		if !ok {
			t.Fatalf("no session %s", id)
		}
		return slices.Contains(s.Command(), "--dangerously-skip-permissions")
	}
	if !yolo(false) {
		t.Fatal("an agent set to YOLO started without it")
	}
	if yolo(true) {
		t.Fatal("an agent started with NoYolo runs in YOLO mode")
	}
}

func TestPluginAgentsNotifySessionMarksAttentionAndNotice(t *testing.T) {
	d, s := projectMCPDaemon(t)
	beforeAtt := s.Info().GetAttentionSeq()
	a := pluginAgents{d}
	a.NotifySession(s.ID(), "Auto-fix", "PR #41: CI / unit")
	info := s.Info()
	if info.GetAttentionSeq() <= beforeAtt {
		t.Fatalf("AttentionSeq did not advance: before=%d after=%d", beforeAtt, info.GetAttentionSeq())
	}
	if n := info.GetNotice(); n == nil || n.GetTitle() != "Auto-fix" || n.GetBody() != "PR #41: CI / unit" {
		t.Fatalf("Notice = %+v; want Auto-fix / PR #41: CI / unit", n)
	}
}

func TestPluginAgentsBackgroundChecksRepoTrustAndSessionSecurity(t *testing.T) {
	d, s := projectMCPDaemon(t)
	d.repoTrust = repotrust.Open(d.dir)
	a := pluginAgents{d}

	// Non-YOLO session reports yolo=false; a YOLO session reports yolo=true.
	if yolo, _ := a.SessionSecurity(s.ID()); yolo {
		t.Fatal("normal session unexpectedly reported yolo=true")
	}
	d.agentFile.mu.Lock()
	claude := d.agentFile.agents["claude"]
	claude.Yolo = true
	d.agentFile.agents["claude"] = claude
	d.agentFile.mu.Unlock()
	yoloID, err := a.Start(t.Context(), "ci", plugin.AgentStart{Agent: "claude", Root: t.TempDir(), Prompt: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if yolo, _ := a.SessionSecurity(yoloID); !yolo {
		t.Fatal("YOLO session did not report yolo=true")
	}
	_ = a.Stop("ci", yoloID)

	// Reset claude to non-YOLO for the repo-trust checks.
	d.agentFile.mu.Lock()
	claude = d.agentFile.agents["claude"]
	claude.Yolo = false
	d.agentFile.agents["claude"] = claude
	d.agentFile.mu.Unlock()

	// Create a git repository containing an untrusted .mako/hooks.toml.
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".mako"), 0o700); err != nil {
		t.Fatal(err)
	}
	gitCmd := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "init.defaultBranch=main"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitCmd("init")
	hooksContent := []byte("[[hook]]\nevent = \"on_session_start\"\ncommand = \"true\"\n")
	hooksPath := filepath.Join(repo, filepath.FromSlash(lifecycle.ProjectFile))
	if err := os.WriteFile(hooksPath, hooksContent, 0o600); err != nil {
		t.Fatal(err)
	}
	gitCmd("add", "-A")
	gitCmd("commit", "-m", "init")

	// Unattended background start must refuse when .mako/hooks.toml is untrusted.
	_, err = a.Start(t.Context(), "mako-git", plugin.AgentStart{
		Agent: "claude", Root: repo, Prompt: "fix", NoYolo: true, Background: true,
	})
	requirePluginError(t, err, plugin.ErrPermissionDenied)
	if !strings.Contains(err.Error(), "not trusted") || !strings.Contains(err.Error(), "mako repo-trust allow") {
		t.Fatalf("untrusted repo hooks did not block background start: err=%v", err)
	}

	// Trusting .mako/hooks.toml unblocks the background start.
	if _, err := d.repoTrust.Trust(repo, lifecycle.ProjectFile, repotrust.Hash(hooksContent)); err != nil {
		t.Fatal(err)
	}
	sid, err := a.Start(t.Context(), "mako-git", plugin.AgentStart{
		Agent: "claude", Root: repo, Prompt: "fix", NoYolo: true, Background: true,
	})
	if err != nil {
		t.Fatalf("trusted repo hooks still blocked background start: %v", err)
	}
	_ = a.Stop("mako-git", sid)

	// Adding an untrusted .mako/worktree.toml must also block background starts.
	wtContent := []byte("setup_cmd = \"true\"\n")
	if err := os.WriteFile(filepath.Join(repo, filepath.FromSlash(gitops.WorktreeConfigFile)), wtContent, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Start(t.Context(), "mako-git", plugin.AgentStart{
		Agent: "claude", Root: repo, Prompt: "fix", NoYolo: true, Background: true,
	}); err == nil || !strings.Contains(err.Error(), "not trusted") {
		t.Fatalf("untrusted worktree.toml did not block background start: err=%v", err)
	}
}

func TestPluginAgentsInheritsSandboxedFolderOnFallbackSpawn(t *testing.T) {
	d, _ := projectMCPDaemon(t)
	wtDir := filepath.Join(t.TempDir(), "boxed-wt")
	subDir := filepath.Join(wtDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Simulate a worktree that previously hosted a sandboxed session (now closed).
	d.auxMu.Lock()
	d.noteSandboxedWorktreeLocked(wtDir)
	d.auxMu.Unlock()

	if got := d.folderSandbox(wtDir); got != agentspec.SandboxWorkspace {
		t.Fatalf("folderSandbox(wtDir) = %q, want %q", got, agentspec.SandboxWorkspace)
	}
	if got := d.folderSandbox(subDir); got != agentspec.SandboxWorkspace {
		t.Fatalf("folderSandbox(subDir) = %q, want %q", got, agentspec.SandboxWorkspace)
	}

	if err := sandbox.Supported(); err != nil {
		t.Skipf("workspace sandbox unsupported on this host: %v", err)
	}

	// Default claude profile has Sandbox == ""; pluginAgents.Start in wtDir must
	// still inherit SandboxWorkspace instead of spawning unsandboxed.
	a := pluginAgents{d}
	child, err := a.Start(t.Context(), "mako-git", plugin.AgentStart{
		Agent: "claude", Root: subDir, Prompt: "fix ci", NoYolo: true, Background: true,
	})
	if err != nil {
		t.Fatalf("sandboxed fallback Start failed: %v", err)
	}
	defer func() { _ = a.Stop("mako-git", child) }()

	if !d.sandboxed(child) {
		t.Fatal("fallback agent spawned in a sandboxed worktree ran unsandboxed")
	}
	_, sb := a.SessionSecurity(child)
	if sb != agentspec.SandboxWorkspace {
		t.Fatalf("SessionSecurity sandbox = %q, want %q", sb, agentspec.SandboxWorkspace)
	}
}

func TestFolderSandboxExternalLinkedWorktreeAndSeedPrecedence(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	d, _ := projectMCPDaemon(t)

	// Create a main git repository and an EXTERNAL linked worktree in a separate temp dir.
	mainRepo := filepath.Join(t.TempDir(), "main-repo")
	if err := os.MkdirAll(mainRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitCmd := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "init.defaultBranch=main"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitCmd(mainRepo, "init")
	if err := os.WriteFile(filepath.Join(mainRepo, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(mainRepo, "add", "README.md")
	gitCmd(mainRepo, "commit", "-m", "init")

	extWT := filepath.Join(t.TempDir(), "ext-wt")
	gitCmd(mainRepo, "worktree", "add", "-b", "feat/ext", extWT)

	// Record a saved sandboxed session running in the main repository.
	seedTestRecord(t, d, sessionstore.Record{
		ID:    "main-boxed",
		Def:   sessionstore.Definition{Sandbox: agentspec.SandboxWorkspace},
		Place: sessionstore.Place{Project: mainRepo},
	})

	// folderSandbox on the external linked worktree MUST inherit the main repository's sandbox!
	if got := d.folderSandbox(extWT); got != agentspec.SandboxWorkspace {
		t.Fatalf("folderSandbox(external linked worktree) = %q, want %q", got, agentspec.SandboxWorkspace)
	}

	// Verify sandboxSeeds precedence in startSessionAs: a stricter seed ("workspace")
	// MUST win over a weaker parent sandbox ("workspace-ssh").
	if err := sandbox.Supported(); err != nil {
		t.Skipf("workspace sandbox unsupported on this host: %v", err)
	}
	seedTestRecord(t, d, sessionstore.Record{
		ID:    "parent-ssh",
		Def:   sessionstore.Definition{Sandbox: agentspec.SandboxWorkspaceSSH},
		Place: sessionstore.Place{Project: mainRepo},
	})

	// Make claude profile default to workspace-ssh so without seed precedence it would stay workspace-ssh.
	d.agentFile.mu.Lock()
	claude := d.agentFile.agents["claude"]
	claude.Sandbox = agentspec.SandboxWorkspaceSSH
	d.agentFile.agents["claude"] = claude
	d.agentFile.mu.Unlock()

	a := pluginAgents{d}
	child, err := a.Start(t.Context(), "mako-git", plugin.AgentStart{
		Agent: "claude", Root: extWT, Prompt: "fix", ParentSessionID: "parent-ssh", NoYolo: true,
	})
	if err != nil {
		t.Fatalf("Start with parent-ssh + workspace seed failed: %v", err)
	}
	defer func() { _ = a.Stop("mako-git", child) }()

	if _, sb := a.SessionSecurity(child); sb != agentspec.SandboxWorkspace {
		t.Fatalf("SessionSecurity sandbox = %q, want %q (stricter workspace seed must beat workspace-ssh parent)", sb, agentspec.SandboxWorkspace)
	}
}

func TestSessionSecurityDetectsACPYOLO(t *testing.T) {
	d, s := projectMCPDaemon(t)
	a := pluginAgents{d}

	if yolo, _ := a.SessionSecurity(s.ID()); yolo {
		t.Fatal("baseline session unexpectedly reported yolo=true")
	}

	d.setACPBridge(s.ID(), d.acpMgr().NewBridge(acpbridge.BridgeOptions{
		SessionID: s.ID(),
		Launch:    agentspec.Launch{Permission: agentspec.PermissionYOLO},
	}))
	defer d.removeACPBridge(s.ID(), nil)

	if yolo, _ := a.SessionSecurity(s.ID()); !yolo {
		t.Fatal("SessionSecurity did not detect ACP PermissionYOLO on live acpBridge")
	}
}

func TestPluginAgentsRefusesStartWhenExpectedBranchChanged(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	d, _ := projectMCPDaemon(t)
	repo := filepath.Join(t.TempDir(), "branch-check")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitCmd := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "init.defaultBranch=main"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitCmd("init")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd("add", "README.md")
	gitCmd("commit", "-m", "init")
	gitCmd("checkout", "-b", "feat/pr-43")

	a := pluginAgents{d}

	// Switch branch to main before pluginAgents.Start executes (simulating deferred approval).
	gitCmd("checkout", "main")
	if _, err := a.Start(t.Context(), "mako-git", plugin.AgentStart{
		Agent: "claude", Root: repo, Prompt: "fix ci", NoYolo: true, ExpectedBranch: "feat/pr-43",
	}); err == nil || !strings.Contains(err.Error(), "checkout branch") {
		t.Fatalf("Start with switched branch should refuse, got err=%v", err)
	}

	// Switching back to the expected branch allows Start to succeed.
	gitCmd("checkout", "feat/pr-43")
	sid, err := a.Start(t.Context(), "mako-git", plugin.AgentStart{
		Agent: "claude", Root: repo, Prompt: "fix ci", NoYolo: true, ExpectedBranch: "feat/pr-43",
	})
	if err != nil {
		t.Fatalf("Start on matching expected branch failed: %v", err)
	}
	_ = a.Stop("mako-git", sid)
}

func TestBackgroundSandboxFloorPersistsAcrossDaemonRestart(t *testing.T) {
	if err := sandbox.Supported(); err != nil {
		t.Skipf("workspace sandbox unsupported on this host: %v", err)
	}
	makoHome := t.TempDir()
	t.Setenv("MAKO_HOME", makoHome)
	dataDir := filepath.Join(makoHome, "plugin-data")
	repo := filepath.Join(t.TempDir(), "boxed-repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	command, fakeRoot := fakeAgent(t, "claude")

	makeDaemon := func() (*Daemon, func()) {
		cfg := &config.Config{
			NodeID: "node",
			Agents: map[string]agentspec.Agent{
				"claude": {
					Command: []string{command},
					Env: map[string]string{
						"MAKO_FAKE_AGENT":   "claude",
						"MAKO_FAKE_ROOT":    fakeRoot,
						"CLAUDE_CONFIG_DIR": fakeRoot,
					},
					Profiles: []agentspec.Profile{
						{Name: "boxed", Sandbox: agentspec.SandboxWorkspace},
					},
				},
			},
		}
		d := New(cfg, slog.New(slog.DiscardHandler))
		d.dir, d.ctx, d.mcp, d.hookBinary = makoHome, t.Context(), nil, "/bin/makod"
		d.projects.set([]*protocol.ProjectScope{{Id: "p-boxed", Name: "boxed", Paths: []string{repo}}})
		if err := d.loadSessions(d.dir); err != nil {
			t.Fatal(err)
		}
		if err := d.projectAgents.messages.load(d.dir); err != nil {
			t.Fatal(err)
		}
		run, err := config.RunDir(d.dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.listenAgentMCP(t.Context(), run); err != nil {
			t.Fatal(err)
		}
		pctx, pcancel := context.WithCancel(t.Context())
		d.plugins = plugin.New(plugin.Config{
			DataDir: dataDir,
			Agents:  pluginAgents{d},
			Git:     d.pluginGitHost(),
			Bundled: builtin.FS,
			Limits: plugin.Limits{
				CPU:                plugin.DefaultLimits.CPU,
				Wall:               plugin.DefaultLimits.Wall,
				Memory:             plugin.DefaultLimits.Memory,
				Storage:            plugin.DefaultLimits.Storage,
				Idle:               time.Minute,
				TickInterval:       time.Hour,
				BackgroundInterval: time.Hour,
			},
		})
		done := make(chan struct{})
		go func() {
			defer close(done)
			d.plugins.Run(pctx)
		}()
		waitFor(t, "mako-git bundled plugin ready", func() bool {
			return findPlugin(d.plugins.List(), "mako-git") != nil
		})
		stop := func() {
			pcancel()
			<-done
			d.sessions.closeAll()
		}
		return d, stop
	}

	// 1. Daemon 1: open a sandboxed session in repo while a background.json schedule exists,
	//    then close the last sandboxed session and shut down Daemon 1.
	scope := protocol.FolderScope(protocol.LocalScopeNode, repo)
	bgPath := filepath.Join(dataDir, "mako-git", "background.json")
	if err := os.MkdirAll(filepath.Dir(bgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bgPath, []byte(`{"interval":20,"scopes":["`+scope+`"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	d1, stop1 := makeDaemon()

	boxedSess, err := d1.openSession(t.Context(), &protocol.OpenSession{
		Agent: "claude", Profile: "boxed", Project: repo,
	})
	if err != nil {
		stop1()
		t.Fatalf("open sandboxed session failed: %v", err)
	}
	if !d1.sandboxed(boxedSess.ID()) {
		stop1()
		t.Fatal("initial session did not run in sandbox")
	}
	if err := d1.closeSession(boxedSess.ID()); err != nil {
		stop1()
		t.Fatalf("close sandboxed session failed: %v", err)
	}
	stop1()

	// Verify background.json persisted the min_sandbox floor when the sandboxed session closed.
	bgRaw, err := os.ReadFile(bgPath)
	if err != nil {
		t.Fatalf("read background.json: %v", err)
	}
	if !strings.Contains(string(bgRaw), `"min_sandbox"`) || !strings.Contains(string(bgRaw), agentspec.SandboxWorkspace) {
		t.Fatalf("background.json missing persisted min_sandbox floor after closing sandboxed session: %s", bgRaw)
	}

	// 2. Restart: create a brand-new Daemon + plugin.Manager against the same MAKO_HOME!
	//    d2 has NO live sessions, NO saved sessions, and an EMPTY in-memory sandboxedWorktrees map.
	d2, stop2 := makeDaemon()
	defer stop2()
	if got := d2.folderSandbox(repo); got != "" {
		t.Fatalf("fresh restarted daemon unexpectedly had in-memory folderSandbox = %q", got)
	}

	// Verify surviving background schedule still carries the persisted workspace sandbox floor
	// and enforces it on fallback launch of an unsandboxed default profile.
	minFloor := d2.plugins.BackgroundMinSandbox("mako-git", repo)
	if minFloor != agentspec.SandboxWorkspace {
		t.Fatalf("restarted plugin manager BackgroundMinSandbox = %q, want %q", minFloor, agentspec.SandboxWorkspace)
	}
	a2 := pluginAgents{d2}
	child, err := a2.Start(t.Context(), "mako-git", plugin.AgentStart{
		Agent: "claude", Root: repo, Prompt: "fix ci", NoYolo: true, Background: true, MinSandbox: minFloor,
	})
	if err != nil {
		t.Fatalf("restarted fallback Start failed: %v", err)
	}
	defer func() { _ = a2.Stop("mako-git", child) }()

	if !d2.sandboxed(child) {
		t.Fatal("fallback agent spawned after daemon restart escaped workspace sandbox!")
	}
	if _, sb := a2.SessionSecurity(child); sb != agentspec.SandboxWorkspace {
		t.Fatalf("restarted fallback SessionSecurity sandbox = %q, want %q", sb, agentspec.SandboxWorkspace)
	}
}
