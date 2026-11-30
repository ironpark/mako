package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agentspec"
	"github.com/ironpark/mako/internal/gitstat"
	"github.com/ironpark/mako/internal/lifecycle"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/protocol"
	"github.com/ironpark/mako/internal/repotrust"
	"github.com/ironpark/mako/internal/sandbox"
)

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
	if _, err := a.Send("ci", "nobody", "x"); err == nil {
		t.Fatal("a message to no session was left")
	}
	child, err := a.Start(t.Context(), "ci", plugin.AgentStart{Agent: "claude", Root: t.TempDir(), Prompt: "look at the build", Name: "CI fixer"})
	if err != nil {
		t.Fatal(err)
	}
	d.sessionMu.Lock()
	parent := d.saved[child].ParentID
	d.sessionMu.Unlock()
	if parent != "plugin:ci" {
		t.Fatalf("the agent's parent is %q", parent)
	}
	if n := a.Running("ci"); n != 1 {
		t.Fatalf("running %d", n)
	}
	if a.Running("other") != 0 {
		t.Fatal("another plugin counts the agent")
	}
	if err := a.Stop("other", child); err == nil {
		t.Fatal("another plugin stopped the agent")
	}
	if err := a.Stop("ci", s.ID()); err == nil {
		t.Fatal("the plugin stopped a session it did not start")
	}
	if err := a.Stop("ci", child); err != nil {
		t.Fatal(err)
	}
	if n := a.Running("ci"); n != 0 {
		t.Fatalf("running %d after the stop", n)
	}
	if _, err := a.Start(t.Context(), "ci", plugin.AgentStart{Agent: "nope", Root: t.TempDir(), Prompt: "x"}); err == nil {
		t.Fatal("an unknown agent started")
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
	if err == nil || !strings.Contains(err.Error(), "not trusted") || !strings.Contains(err.Error(), "mako repo-trust allow") {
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
	if err := os.WriteFile(filepath.Join(repo, filepath.FromSlash(gitstat.WorktreeConfigFile)), wtContent, 0o600); err != nil {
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
	d.sessionMu.Lock()
	d.noteSandboxedWorktreeLocked(wtDir)
	d.sessionMu.Unlock()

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
	d.sessionMu.Lock()
	d.saved["main-boxed"] = savedSession{
		Info:    &protocol.SessionInfo{Id: "main-boxed", Project: mainRepo},
		Sandbox: agentspec.SandboxWorkspace,
	}
	d.sessionMu.Unlock()

	// folderSandbox on the external linked worktree MUST inherit the main repository's sandbox!
	if got := d.folderSandbox(extWT); got != agentspec.SandboxWorkspace {
		t.Fatalf("folderSandbox(external linked worktree) = %q, want %q", got, agentspec.SandboxWorkspace)
	}

	// Verify sandboxSeeds precedence in startSessionAs: a stricter seed ("workspace")
	// MUST win over a weaker parent sandbox ("workspace-ssh").
	if err := sandbox.Supported(); err != nil {
		t.Skipf("workspace sandbox unsupported on this host: %v", err)
	}
	d.sessionMu.Lock()
	d.saved["parent-ssh"] = savedSession{
		Info:    &protocol.SessionInfo{Id: "parent-ssh", Project: mainRepo},
		Sandbox: agentspec.SandboxWorkspaceSSH,
	}
	d.sessionMu.Unlock()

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

	d.setACPBridge(s.ID(), &acpBridge{
		launch: agentspec.Launch{Permission: agentspec.PermissionYOLO},
	})
	defer d.removeACPBridge(s.ID(), nil)

	if yolo, _ := a.SessionSecurity(s.ID()); !yolo {
		t.Fatal("SessionSecurity did not detect ACP PermissionYOLO on live acpBridge")
	}
}
