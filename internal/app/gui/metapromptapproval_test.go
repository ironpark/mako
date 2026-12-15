package gui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	agentMetaPrompt = "---\ndescription: Lint a file\nargs: [{name: file, type: file, required: true}]\n---\nLint {{file}}.\n"

	v2WorkflowMetaPrompt = "---\ndescription: Run security review workflow\ntags: [review, security]\nmode: workflow\nargs:\n  - name: target\n    type: file\n    required: true\n---\nInspect {{target}}.\n"
)

func metaPromptApproval(name, content string, replace bool) *protocol.Approval {
	input, _ := json.Marshal(map[string]any{"name": name, "content": content, "replace": replace})
	return &protocol.Approval{Id: "a-" + name, Tool: "save_meta_prompt", Kind: protocol.ToolMetaPrompt, Detail: "//" + name, Input: string(input)}
}

func metaPromptApprovalScoped(name, scope, content string, replace bool) *protocol.Approval {
	input, _ := json.Marshal(map[string]any{"name": name, "scope": scope, "content": content, "replace": replace})
	return &protocol.Approval{Id: "a-" + name, Tool: "save_meta_prompt", Kind: protocol.ToolMetaPrompt, Detail: "//" + name, Input: string(input)}
}

func metaPromptOfflineModel(t *testing.T) (*model, *chatState, string) {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	dir, _ := config.MetaPromptsDir()
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Project: "/tmp/p"}})
	return m, m.chatState("s"), dir
}

func TestWindowApprovesMetaPromptWithoutLocalWrite(t *testing.T) {
	m, _, dir := metaPromptOfflineModel(t)
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Approval: metaPromptApproval("lint", agentMetaPrompt, false)}})
	a := signal.Peek(m.approvalOfSession("s"))
	if ans := m.answerMetaPrompt(a); ans.GetDecision() != protocol.DecisionAllow || ans.GetOption() != "" {
		t.Fatalf("a valid approval is answered %v", ans)
	}
	m.saveMetaPromptApproval("s", a)
	if signal.Peek(m.approvalOfSession("s")) != nil {
		t.Fatal("approval was not cleared after saveMetaPromptApproval")
	}
	if _, err := os.Stat(filepath.Join(dir, "lint.md")); !os.IsNotExist(err) {
		t.Fatalf("GUI should not write meta prompt directly to disk (daemon saves on allow), stat err = %v", err)
	}
	if ans := m.answerMetaPrompt(metaPromptApproval("lint", agentMetaPrompt, true)); ans.GetDecision() != protocol.DecisionAllow || ans.GetOption() != "" {
		t.Fatalf("a replace allowed is answered %v", ans)
	}
}

func TestV2WorkflowMetaPromptApproval(t *testing.T) {
	m, _, _ := metaPromptOfflineModel(t)
	a := metaPromptApprovalScoped("sec-review", string(spec.ScopeUser), v2WorkflowMetaPrompt, false)

	r := readMetaPromptRequest(a)
	if r.err != nil {
		t.Fatalf("readMetaPromptRequest err = %v", r.err)
	}
	if r.Scope != spec.ScopeUser {
		t.Fatalf("Scope = %q, want %q", r.Scope, spec.ScopeUser)
	}
	if r.mp == nil || r.mp.Mode != spec.ModeWorkflow || len(r.mp.Tags) != 2 {
		t.Fatalf("parsed meta prompt = %+v, want workflow with 2 tags", r.mp)
	}
	if ans := m.answerMetaPrompt(a); ans.GetDecision() != protocol.DecisionAllow {
		t.Fatalf("answerMetaPrompt = %v, want allow", ans)
	}

	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Approval: a}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return approvalCard(m, "s") }, ggui.Sz(640, 900))
	t.Cleanup(p.Close)
	p.Frame()
	sem := p.Semantics().String()
	for _, want := range []string{
		Tf("Save the meta prompt //%s?", "sec-review"),
		T("User"),
		T("Workflow"),
		"#review",
		"Run security review workflow",
		T("Save meta prompt"),
		T("It is saved in your user meta prompts folder (~/.mako/meta-prompts), and called in Chat as // and its name."),
	} {
		if !strings.Contains(sem, want) {
			t.Errorf("v2 workflow card missing %q:\n%s", want, sem)
		}
	}
}

// Remote-aware approval diff fetches existing content from the daemon for both
// project and user scopes so diffs render accurately on local and remote nodes.
func TestMetaPromptApprovalRemoteAwareDiffFromDaemon(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	repo := t.TempDir()
	initTestGitRepo(t, repo)

	projDir := filepath.Join(repo, ".mako", "meta-prompts")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldBody := "---\ndescription: Old project lint\n---\nLint old line.\n"
	newBody := "---\ndescription: New project lint\n---\nLint new line.\n"
	if err := os.WriteFile(filepath.Join(projDir, "lint.md"), []byte(oldBody), 0o644); err != nil {
		t.Fatal(err)
	}

	d, cfg := startTestMetaDaemon(t, nil)
	m := newModel(cfg, d.Socket())
	m.link.setEmbedded(d.Socket())
	m.link.setLinked(true)
	t.Cleanup(func() { m.link.hangUp() })

	a := metaPromptApprovalScoped("lint", string(spec.ScopeProject), newBody, true)
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: cfg.NodeID, Agent: "claude", Project: repo, Approval: a}})

	p := ggui.ProbeBuilder(func() ggui.Widget { return approvalCard(m, "s") }, ggui.Sz(640, 900))
	t.Cleanup(p.Close)
	m.post = p.Post
	p.Frame()

	// Wait for daemon ListMetaPrompts fetch to populate diff lines from oldBody -> newBody.
	probeUntil(t, p, "project replace diff loaded from daemon", func() bool {
		sem := p.Semantics().String()
		return strings.Contains(sem, "Lint old line.") && strings.Contains(sem, "Lint new line.")
	})
	sem := p.Semantics().String()
	for _, want := range []string{
		Tf("Replace the project meta prompt //%s?", "lint"),
		T("Replace"),
		T("Project"),
		T("Save meta prompt"),
	} {
		if !strings.Contains(sem, want) {
			t.Errorf("project replace diff card missing %q:\n%s", want, sem)
		}
	}
}

func TestProjectScopeApprovalAndCmdEnter(t *testing.T) {
	m, _, dir := metaPromptOfflineModel(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lint.md"), []byte("User copy of lint"), 0o600); err != nil {
		t.Fatal(err)
	}

	a := metaPromptApprovalScoped("lint", string(spec.ScopeProject), v2WorkflowMetaPrompt, false)
	if ans := m.answerMetaPrompt(a); ans.GetDecision() != protocol.DecisionAllow {
		t.Fatalf("project scope answerMetaPrompt = %v, want allow even when user file exists", ans)
	}

	signal.Set(m.layout.Selected, "s")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Approval: a}})
	m.answerSelected(protocol.DecisionAllow)
	if signal.Peek(m.approvalOfSession("s")) != nil {
		t.Fatal("answerSelected(DecisionAllow) did not approve project-scope meta prompt")
	}
}

func TestWindowDeclinesInvalidMetaPromptApprovals(t *testing.T) {
	m, _, dir := metaPromptOfflineModel(t)
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, "lint.md"), []byte("Mine"), 0o600)
	for _, c := range []struct {
		a    *protocol.Approval
		want string
	}{
		{metaPromptApproval("../escape", agentMetaPrompt, true), "is not a meta prompt's name"},
		{metaPromptApproval("a/b", agentMetaPrompt, true), "is not a meta prompt's name"},
		{metaPromptApproval(".hidden", agentMetaPrompt, true), "is not a meta prompt's name"},
		{metaPromptApproval("", agentMetaPrompt, false), "is not a meta prompt's name"},
		{metaPromptApprovalScoped("lint", "global", agentMetaPrompt, false), "unsupported scope"},
		{metaPromptApprovalScoped("lint", string(spec.ScopeBuiltin), agentMetaPrompt, false), "unsupported scope"},
		{metaPromptApproval("bad", "{{nope}}", false), "nope"},
		{metaPromptApproval("bad-mode", "---\nmode: invalid\n---\nHi\n", false), "mode"},
		{metaPromptApproval("bad-tags", "---\ntags: [\"bad tag!\"]\n---\nHi\n", false), "tag"},
		{metaPromptApproval("bad-block", "{#if true}unclosed", false), "if"},
		{&protocol.Approval{Id: "x", Kind: protocol.ToolMetaPrompt, Input: "{"}, "does not read"},
	} {
		ans := m.answerMetaPrompt(c.a)
		if ans.GetDecision() != protocol.DecisionDeny || !strings.Contains(ans.GetMessage(), c.want) {
			t.Errorf("%s: %v, want deny containing %q", c.a.GetInput(), ans, c.want)
		}
	}
}
