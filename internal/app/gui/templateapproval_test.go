package gui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	agentTemplate = "---\ndescription: Lint a file\nargs: [{name: file, required: true}]\n---\nLint {{file}}.\n"

	v2WorkflowMetaPrompt = "---\ndescription: Run security review workflow\ntags: [review, security]\nmode: workflow\nargs:\n  - name: target\n    type: file\n    required: true\n---\nInspect {{target}}.\n"
)

// templateApproval is an approval of the kind save_meta_prompt asks with no
// explicit scope (which defaults to user scope).
func templateApproval(name, content string, replace bool) *protocol.Approval {
	input, _ := json.Marshal(map[string]any{"name": name, "content": content, "replace": replace})
	return &protocol.Approval{Id: "a-" + name, Tool: "save_meta_prompt", Kind: protocol.ToolMetaPrompt, Detail: "//" + name, Input: string(input)}
}

// templateApprovalScoped is an approval of the kind save_meta_prompt asks with
// an explicit scope.
func templateApprovalScoped(name, scope, content string, replace bool) *protocol.Approval {
	input, _ := json.Marshal(map[string]any{"name": name, "scope": scope, "content": content, "replace": replace})
	return &protocol.Approval{Id: "a-" + name, Tool: "save_meta_prompt", Kind: protocol.ToolMetaPrompt, Detail: "//" + name, Input: string(input)}
}

// templateModel is a window with a session of Claude, Chat's composer
// state for it, and no daemon.
func templateModel(t *testing.T) (*model, *chatState, string) {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	dir, _ := config.MetaPromptsDir()
	m := newModel(config.Default(), "")
	m.Sessions.Set([]*protocol.SessionInfo{{Id: "s", Agent: "claude", Project: "/tmp/p"}})
	return m, m.chatState("s"), dir
}

// templatesListed are the names the composer lists for a draft of two
// slashes.
func templatesListed(m *model, state *chatState) string {
	state.draft.Set("//")
	m.readTemplates(state, false)
	return ggui.Untrack(func() string {
		var names []string
		for _, it := range m.menuItems("s", state) {
			names = append(names, it.name)
		}
		return strings.Join(names, " ")
	})
}

// Allowed, the window validates the meta prompt approval and answers
// DecisionAllow without writing to local disk (the daemon saves atomically upon
// allow). Once present in the meta-prompts directory, it is listed in // and a
// replace approval is also answered DecisionAllow.
func TestAWindowSavesAnAgentsTemplate(t *testing.T) {
	m, state, dir := templateModel(t)
	if got := templatesListed(m, state); strings.Contains(got, "//lint") {
		t.Fatalf("listed %q before", got)
	}
	m.Sessions.Set([]*protocol.SessionInfo{{Id: "s", Agent: "claude", Approval: templateApproval("lint", agentTemplate, false)}})
	a := ggui.Peek(m.approvalOfSession("s"))
	if ans := m.answerTemplate(a); ans.GetDecision() != protocol.DecisionAllow || ans.GetOption() != "" {
		t.Fatalf("a valid approval is answered %v", ans)
	}
	m.saveTemplateApproval("s", a)
	if ggui.Peek(m.approvalOfSession("s")) != nil {
		t.Fatal("approval was not cleared after saveTemplateApproval")
	}
	if _, err := os.Stat(filepath.Join(dir, "lint.md")); !os.IsNotExist(err) {
		t.Fatalf("GUI should not write meta prompt directly to disk (daemon saves on allow), stat err = %v", err)
	}
	// Simulate the daemon saving atomically on DecisionAllow.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lint.md"), []byte(agentTemplate), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := templatesListed(m, state); !strings.Contains(got, "//lint") {
		t.Fatalf("listed %q after, want //lint", got)
	}
	if ans := m.answerTemplate(templateApproval("lint", agentTemplate, true)); ans.GetDecision() != protocol.DecisionAllow || ans.GetOption() != "" {
		t.Fatalf("a replace allowed is answered %v", ans)
	}
}

// Valid v2 meta prompts (including tags and mode: workflow) pass static
// validation and render in the approval card.
func TestV2WorkflowMetaPromptApproval(t *testing.T) {
	m, _, _ := templateModel(t)
	a := templateApprovalScoped("sec-review", string(spec.ScopeUser), v2WorkflowMetaPrompt, false)

	r := readTemplateRequest(a)
	if r.err != nil {
		t.Fatalf("readTemplateRequest err = %v", r.err)
	}
	if r.Scope != spec.ScopeUser {
		t.Fatalf("Scope = %q, want %q", r.Scope, spec.ScopeUser)
	}
	if r.mp == nil || r.mp.Mode != spec.ModeWorkflow || len(r.mp.Tags) != 2 {
		t.Fatalf("parsed meta prompt = %+v, want workflow with 2 tags", r.mp)
	}
	if ans := m.answerTemplate(a); ans.GetDecision() != protocol.DecisionAllow {
		t.Fatalf("answerTemplate = %v, want allow", ans)
	}

	m.Sessions.Set([]*protocol.SessionInfo{{Id: "s", Agent: "claude", Approval: a}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return approvalCard(m, "s") }, ggui.Sz(640, 900))
	t.Cleanup(p.Close)
	p.Frame()
	sem := p.Semantics().String()
	for _, want := range []string{
		Tf("Save the template //%s?", "sec-review"),
		T("User"),
		"Run security review workflow",
		T("Save template"),
		T("It is saved in your user meta prompts folder (~/.mako/meta-prompts), and called in Chat as // and its name."),
	} {
		if !strings.Contains(sem, want) {
			t.Errorf("v2 workflow card missing %q:\n%s", want, sem)
		}
	}
}

// A project-scope approval succeeds even when a user meta prompt of the same
// name already exists in ~/.mako/meta-prompts (and replace is false), never
// reads the user file as r.old, and can be approved via Cmd+Enter as well.
func TestProjectScopeApprovalIgnoresLocalUserFile(t *testing.T) {
	m, _, dir := templateModel(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lint.md"), []byte("User copy of lint"), 0o600); err != nil {
		t.Fatal(err)
	}

	a := templateApprovalScoped("lint", string(spec.ScopeProject), v2WorkflowMetaPrompt, false)
	r := readTemplateRequest(a)
	if r.err != nil {
		t.Fatalf("readTemplateRequest err = %v", r.err)
	}
	if r.Scope != spec.ScopeProject {
		t.Fatalf("Scope = %q, want %q", r.Scope, spec.ScopeProject)
	}
	if r.old != nil {
		t.Fatalf("project scope should not read local user file into r.old, got %q", r.old)
	}
	if ans := m.answerTemplate(a); ans.GetDecision() != protocol.DecisionAllow {
		t.Fatalf("project scope answerTemplate = %v, want allow even when user file exists", ans)
	}

	// Keyboard approval (Cmd+Enter -> answerSelected) must also approve it.
	m.Selected.Set("s")
	m.Sessions.Set([]*protocol.SessionInfo{{Id: "s", Agent: "claude", Approval: a}})
	m.answerSelected(protocol.DecisionAllow)
	if ggui.Peek(m.approvalOfSession("s")) != nil {
		t.Fatal("answerSelected(DecisionAllow) did not approve project-scope meta prompt")
	}

	// Card shows project scope clearly and offers Save template.
	m.Sessions.Set([]*protocol.SessionInfo{{Id: "s", Agent: "claude", Approval: a}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return approvalCard(m, "s") }, ggui.Sz(640, 900))
	t.Cleanup(p.Close)
	p.Frame()
	sem := p.Semantics().String()
	for _, want := range []string{
		Tf("Save the project template //%s?", "lint"),
		T("Project"),
		T("Save template"),
		T("It is saved in this project's .mako/meta-prompts folder and trusted automatically, and called in Chat as // and its name."),
	} {
		if !strings.Contains(sem, want) {
			t.Errorf("project card missing %q:\n%s", want, sem)
		}
	}

	// Even with replace=true in project scope, r.old stays nil (no diff against local user file).
	aReplace := templateApprovalScoped("lint", string(spec.ScopeProject), v2WorkflowMetaPrompt, true)
	if rRep := readTemplateRequest(aReplace); rRep.old != nil {
		t.Fatalf("project replace should not read local user file into r.old, got %q", rRep.old)
	}
}

// Local user files or built-in names do not trigger a stale GUI-side conflict
// refusal (the daemon enforces replace, built-ins, and target scope before
// opening the approval and again on write).
func TestGUIValidateDoesNotBlockOnLocalConflicts(t *testing.T) {
	m, _, dir := templateModel(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lint.md"), []byte("Mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, a := range []*protocol.Approval{
		templateApproval("lint", agentTemplate, false),
		templateApproval(spec.MetaName, agentTemplate, false),
		templateApprovalScoped(spec.MetaName, string(spec.ScopeProject), agentTemplate, false),
	} {
		if ans := m.answerTemplate(a); ans.GetDecision() != protocol.DecisionAllow {
			t.Errorf("%s: got %v, want allow", a.GetInput(), ans)
		}
	}
}

// What the window will not save it answers declined, saying why, and
// leaves the folder as it was: an invalid name (including path traversal),
// an unsupported scope, invalid JSON, or invalid v2 syntax.
func TestAWindowDeclinesWhatItWillNotSave(t *testing.T) {
	m, _, dir := templateModel(t)
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, "lint.md"), []byte("Mine"), 0o600)
	for _, c := range []struct {
		a    *protocol.Approval
		want string
	}{
		{templateApproval("../escape", agentTemplate, true), "is not a meta prompt's name"},
		{templateApproval("a/b", agentTemplate, true), "is not a meta prompt's name"},
		{templateApproval(".hidden", agentTemplate, true), "is not a meta prompt's name"},
		{templateApproval("", agentTemplate, false), "is not a meta prompt's name"},
		{templateApprovalScoped("lint", "global", agentTemplate, false), "unsupported scope"},
		{templateApprovalScoped("lint", string(spec.ScopeBuiltin), agentTemplate, false), "unsupported scope"},
		{templateApproval("bad", "{{nope}}", false), "nope"},
		{templateApproval("bad-mode", "---\nmode: invalid\n---\nHi\n", false), "mode"},
		{templateApproval("bad-tags", "---\ntags: [\"bad tag!\"]\n---\nHi\n", false), "tag"},
		{templateApproval("bad-block", "{#if true}unclosed", false), "if"},
		{&protocol.Approval{Id: "x", Kind: protocol.ToolMetaPrompt, Input: "{"}, "does not read"},
	} {
		ans := m.answerTemplate(c.a)
		if ans.GetDecision() != protocol.DecisionDeny || !strings.Contains(ans.GetMessage(), c.want) {
			t.Errorf("%s: %v, want deny containing %q", c.a.GetInput(), ans, c.want)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || entries[0].Name() != "lint.md" {
		t.Fatalf("the folder holds %v", entries)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "lint.md")); string(data) != "Mine" {
		t.Fatalf("the user's template became %q", data)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "escape.md")); !os.IsNotExist(err) {
		t.Fatal("a template left the folder")
	}
}

// Chat's card shows the meta prompt asked for and saves it; one that replaces
// the user's or a built-in shows the appropriate title, project scope shows its
// scope title/footer, and an unreadable request offers no save.
func TestTheTemplateCard(t *testing.T) {
	m, _, dir := templateModel(t)
	show := func(a *protocol.Approval) (*ggui.Probe, string) {
		m.Sessions.Set([]*protocol.SessionInfo{{Id: "s", Agent: "claude", Approval: a}})
		p := ggui.ProbeBuilder(func() ggui.Widget { return approvalCard(m, "s") }, ggui.Sz(640, 900))
		t.Cleanup(p.Close)
		p.Frame()
		return p, p.Semantics().String()
	}
	p, sem := show(templateApproval("lint", agentTemplate, false))
	for _, want := range []string{Tf("Save the template //%s?", "lint"), T("User"), "Lint a file", T("Save template"), T("Decline")} {
		if !strings.Contains(sem, want) {
			t.Errorf("the card has no %q:\n%s", want, sem)
		}
	}
	p.Tap(T("Save template"))
	if ggui.Peek(m.approvalOfSession("s")) != nil {
		t.Fatal("Save template did not clear the pending approval")
	}
	if _, err := os.Stat(filepath.Join(dir, "lint.md")); !os.IsNotExist(err) {
		t.Fatalf("Save template should let daemon write file, stat err = %v", err)
	}
	// Simulate the daemon having written lint.md so user replace diff card renders.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lint.md"), []byte(agentTemplate), 0o600); err != nil {
		t.Fatal(err)
	}

	_, sem = show(templateApproval("lint", strings.Replace(agentTemplate, "Lint {{file}}.", "Lint {{file}} twice.", 1), true))
	if !strings.Contains(sem, Tf("Replace your template //%s?", "lint")) || !strings.Contains(sem, T("Save template")) {
		t.Fatalf("a replace's card:\n%s", sem)
	}

	// Built-in override in user scope uses v2 spec.BuiltinMetaPrompt (//meta).
	_, sem = show(templateApproval(spec.MetaName, agentTemplate, true))
	if !strings.Contains(sem, Tf("Stand in for the built-in //%s?", spec.MetaName)) || !strings.Contains(sem, T("Save template")) {
		t.Fatalf("a built-in override card:\n%s", sem)
	}

	// Built-in override in project scope distinguishes project scope.
	_, sem = show(templateApprovalScoped(spec.MetaName, string(spec.ScopeProject), agentTemplate, true))
	if !strings.Contains(sem, Tf("Stand in for the built-in //%s in this project?", spec.MetaName)) || !strings.Contains(sem, T("Save template")) {
		t.Fatalf("a project built-in override card:\n%s", sem)
	}

	// Project replace distinguishes project scope.
	_, sem = show(templateApprovalScoped("lint", string(spec.ScopeProject), agentTemplate, true))
	if !strings.Contains(sem, Tf("Replace the project template //%s?", "lint")) || !strings.Contains(sem, T("Save template")) {
		t.Fatalf("a project replace card:\n%s", sem)
	}

	// Invalid scope / unreadable request renders destructive message and omits Save template.
	_, sem = show(templateApprovalScoped("lint", "invalid", agentTemplate, false))
	if !strings.Contains(sem, "unsupported scope") || strings.Contains(sem, T("Save template")) {
		t.Fatalf("an invalid scope card:\n%s", sem)
	}
}
