package gui

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/instructions"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func newInstructionTestModel(t *testing.T) (*model, string) {
	t.Helper()
	m, _ := newDaemonBackedModel(t)
	signal.Set(m.sessions.Agents, []string{"claude", "claude:reviewer", "codex", "agy"})
	dir, err := config.InstructionsDir()
	if err != nil {
		t.Fatal(err)
	}
	return m, dir
}

func TestInstructionsTabOrderAndSearchIndex(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	p, ok := settingsPageOf("instructions")
	if !ok {
		t.Fatal("instructions section not registered in settingsNav")
	}
	if p.label != "Agents" {
		t.Fatalf("instructions page = %q, want Agents", p.label)
	}
	var ids []string
	for _, s := range p.sections {
		ids = append(ids, s.id)
	}
	want := []string{"agents", "instructions", "teams", "usage"}
	if !slices.Equal(ids, want) {
		t.Fatalf("Agents tabs = %v, want %v", ids, want)
	}

	m := newModel(config.Default(), "")
	shown := settingsShown(m)
	for _, tc := range []struct {
		query   string
		section string
	}{
		{"instructions", "instructions"},
		{"tex math", "agents"},
		{"system prompt", "instructions"},
	} {
		hits := searchSettings(tc.query, shown)
		if !slices.ContainsFunc(hits, func(h settingsHit) bool { return h.Section == tc.section }) {
			t.Errorf("searchSettings(%q) did not hit section %q; got %+v", tc.query, tc.section, hits)
		}
	}
}

func TestInstructionSettingsListsBuiltinAndBrokenFiles(t *testing.T) {
	m, dir := newInstructionTestModel(t)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "broken.md"), []byte("---\nname: [unclosed\n---\nhello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "_common.md"), []byte("---\nname: Common\n---\nShared rules.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, widget.Scroll(settingsContent(m, "instructions")))
	}, ggui.Sz(1200, 1200))
	defer p.Close()
	p.Frame()

	sem := p.Semantics().String()
	for _, want := range []string{
		T("Built-in"),
		"TeX math in Chat",
		T("Partials (@use)"),
		"Common",
		T("Broken instruction files"),
		"broken.md",
		T("Customize copy"),
		T("Delivery by agent"),
		"Claude Code",
		Tf("Native (%s)", "--append-system-prompt-file"),
		"Codex",
		Tf("Native (%s)", "developer_instructions"),
		"AGY",
		Tf("Native (%s)", "SessionStart hook"),
	} {
		if !strings.Contains(sem, want) {
			t.Fatalf("missing %q in instructions settings:\n%s", want, sem)
		}
	}
}

func TestInstructionSettingsToggleBuiltinChatTexOffAndOn(t *testing.T) {
	m, dir := newInstructionTestModel(t)
	pg := newInstructionPage(m)

	drafts := signal.Peek(pg.drafts)
	if len(drafts) != 1 || drafts[0].File != instructions.BuiltinChatTex || !drafts[0].Enabled || drafts[0].Overridden {
		t.Fatalf("initial drafts = %+v", drafts)
	}
	texID := drafts[0].ID

	// Toggle OFF -> saves override file with enabled: false, stays in read-only built-in view.
	pg.toggleBuiltin(texID, false)
	drafts = signal.Peek(pg.drafts)
	if len(drafts) != 1 || drafts[0].Enabled || !drafts[0].Overridden || !drafts[0].showReadOnlyBuiltin() {
		t.Fatalf("after toggle OFF: %+v", drafts)
	}
	overridePath := filepath.Join(dir, instructions.BuiltinChatTex)
	raw, err := os.ReadFile(overridePath)
	if err != nil {
		t.Fatalf("expected override file on disk after toggle OFF: %v", err)
	}
	if !strings.Contains(string(raw), "enabled: false") {
		t.Fatalf("override file missing enabled: false:\n%s", raw)
	}

	// Toggle back ON without content edits -> deletes override file and restores clean built-in.
	pg.toggleBuiltin(texID, true)
	drafts = signal.Peek(pg.drafts)
	if len(drafts) != 1 || !drafts[0].Enabled || drafts[0].Overridden || !drafts[0].showReadOnlyBuiltin() {
		t.Fatalf("after toggle ON: %+v", drafts)
	}
	if _, err := os.Stat(overridePath); !os.IsNotExist(err) {
		t.Fatalf("expected override file removed when re-enabled without edits, stat err = %v", err)
	}
}

func TestInstructionSettingsUserTemplateCRUDChipsAndValidation(t *testing.T) {
	m, dir := newInstructionTestModel(t)
	pg := newInstructionPage(m)

	id := pg.addNew()
	pg.update(id, func(d *instructionDraft) {
		d.Name = "Korean & concise"
		d.Stem = "korean-concise"
		d.AutoStem = false
		d.Description = "Always reply concisely in Korean."
		d.Agents = "claude, codex"
		d.ExcludeAgents = "codex:fast"
		d.Order = 5
		d.Body = "Reply concisely for "
	})

	// Render editor and click {{project}} variable insertion chip.
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, widget.Scroll(instructionEditorDetail(m, pg, id)))
	}, ggui.Sz(960, 1200))
	defer p.Close()
	p.Frame()

	chipBtn, ok := p.Semantics().Find(ggui.RoleButton, Tf("Insert %s", "{{project}}"))
	if !ok {
		t.Fatalf("missing {{project}} variable chip:\n%s", p.Semantics().String())
	}
	p.Click(chipBtn.Rect.Center())
	p.Frame()

	if got := pg.peekDraft(id).Body; !strings.Contains(got, "{{project}}") {
		t.Fatalf("body after clicking variable chip = %q, want {{project}}", got)
	}

	// Save via daemon RPC.
	pg.save(id)
	if errText := pg.peekDraft(id).Err; errText != "" {
		t.Fatalf("save failed: %s", errText)
	}
	if pg.peekDraft(id).edited() {
		t.Fatal("draft still reports edited after save")
	}

	files, broken := instructions.LoadDir(dir)
	if len(files) != 1 || len(broken) != 0 {
		t.Fatalf("LoadDir = %v, broken = %v", files, broken)
	}
	saved := files[0]
	if saved.Filename != "korean-concise.md" || saved.Name != "Korean & concise" || saved.Order != 5 ||
		!slices.Equal(saved.Agents, []string{"claude", "codex"}) || !slices.Equal(saved.ExcludeAgents, []string{"codex:fast"}) ||
		!strings.Contains(saved.Body, "{{project}}") {
		t.Fatalf("saved instruction mismatch: %+v", saved)
	}

	// Forbidden JS script block triggers live validation error and blocks save.
	pg.update(id, func(d *instructionDraft) {
		d.Body = "```js run\nconst x = 1;\n```\n{{x}}\n"
	})
	p.Frame()
	if !strings.Contains(p.Semantics().String(), T("Error")) {
		t.Fatalf("expected live validation error badge for forbidden js block:\n%s", p.Semantics().String())
	}
	pg.save(id)
	if pg.peekDraft(id).Err == "" {
		t.Fatal("expected save to reject forbidden js block")
	}

	// Revert restores last saved body and clears error.
	pg.revert(id)
	if cur := pg.peekDraft(id); cur.edited() || cur.Err != "" || !strings.Contains(cur.Body, "{{project}}") {
		t.Fatalf("revert left unexpected draft: %+v", cur)
	}

	// Rename writes new file and removes old file.
	pg.update(id, func(d *instructionDraft) { d.Stem = "concise-ko" })
	pg.save(id)
	if errText := pg.peekDraft(id).Err; errText != "" {
		t.Fatalf("rename save failed: %s", errText)
	}
	if _, err := os.Stat(filepath.Join(dir, "korean-concise.md")); !os.IsNotExist(err) {
		t.Fatal("old file remained after rename")
	}
	if _, err := os.Stat(filepath.Join(dir, "concise-ko.md")); err != nil {
		t.Fatalf("renamed file missing: %v", err)
	}

	// Delete removes file from disk and drafts.
	pg.remove(id)
	if _, err := os.Stat(filepath.Join(dir, "concise-ko.md")); !os.IsNotExist(err) {
		t.Fatal("deleted instruction file remained on disk")
	}
	if slices.ContainsFunc(signal.Peek(pg.drafts), func(d instructionDraft) bool { return d.ID == id }) {
		t.Fatal("deleted instruction remained in drafts")
	}
}

func TestInstructionSettingsCustomizeAndResetBuiltin(t *testing.T) {
	m, dir := newInstructionTestModel(t)
	pg := newInstructionPage(m)
	texID := signal.Peek(pg.drafts)[0].ID

	// Customize built-in copy.
	pg.customizeBuiltin(texID)
	if pg.peekDraft(texID).showReadOnlyBuiltin() {
		t.Fatal("expected built-in to enter editor after Customize copy")
	}
	pg.update(texID, func(d *instructionDraft) {
		d.Body = "Custom TeX math instructions for {{agent}}."
	})
	pg.save(texID)
	if errText := pg.peekDraft(texID).Err; errText != "" {
		t.Fatalf("saving customized built-in failed: %s", errText)
	}
	overridePath := filepath.Join(dir, instructions.BuiltinChatTex)
	raw, err := os.ReadFile(overridePath)
	if err != nil || !strings.Contains(string(raw), "Custom TeX math instructions") {
		t.Fatalf("override file not written properly: %v\n%s", err, raw)
	}

	// Reset to default removes override file and returns to read-only built-in view.
	pg.resetBuiltin(texID)
	if _, err := os.Stat(overridePath); !os.IsNotExist(err) {
		t.Fatalf("override file remained after Reset to default: %v", err)
	}
	after := pg.peekDraft(texID)
	if after.Overridden || after.Customizing || !after.Enabled || !after.showReadOnlyBuiltin() {
		t.Fatalf("after Reset to default: %+v", after)
	}
	if !strings.Contains(after.Body, "Mako's Chat view") {
		t.Fatalf("built-in body not restored: %q", after.Body)
	}
}

func TestInstructionPreviewModalLayersDeliveryWarningAndErrors(t *testing.T) {
	m, dir := newInstructionTestModel(t)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "team-rules.md"), []byte("---\nname: Team Rules\nenabled: true\norder: 10\n---\nAlways check tests on {{agent}}.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ps := newInstructionPreviewState("claude")
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, instructionPreviewDialog(m, ps))
	}, ggui.Sz(1000, 800))
	defer p.Close()

	// Preview with normal layers (Layer 1 Core + Layer 2 Built-in + Layer 3 User).
	ps.openFor(m, "claude", "", "")
	p.Frame()

	sem := p.Semantics().String()
	for _, want := range []string{
		T("Assembled instructions preview"),
		Tf("Native (%s)", "--append-system-prompt-file"),
		T("Layer 1 · Mako Core"),
		T("Layer 2 · Built-in"),
		T("Layer 3 · User"),
		"Team Rules",
		"Always check tests on claude.",
	} {
		if !strings.Contains(sem, want) {
			t.Fatalf("preview modal missing %q:\n%s", want, sem)
		}
	}

	// Switch to AGY -> SessionStart hook delivery.
	ps.openFor(m, "agy", "", "")
	p.Frame()
	if !strings.Contains(p.Semantics().String(), Tf("Native (%s)", "SessionStart hook")) {
		t.Fatalf("expected AGY SessionStart hook delivery:\n%s", p.Semantics().String())
	}

	// Large draft (>2000 tokens) triggers warning badge.
	largeBody := "---\nname: Huge Draft\nenabled: true\norder: 20\n---\n" + strings.Repeat("detailed rule text ", 600) + "\n"
	ps.openFor(m, "claude", "huge.md", largeBody)
	p.Frame()
	if !strings.Contains(p.Semantics().String(), T("Large context (>2,000 tokens)")) {
		t.Fatalf("expected >2000 tokens warning badge:\n%s", p.Semantics().String())
	}

	// Broken draft reports render/parse error inside the modal.
	ps.openFor(m, "claude", "bad.md", "---\nname: Bad\nenabled: true\n---\n{#if project}unclosed\n")
	p.Frame()
	if !strings.Contains(p.Semantics().String(), "bad.md") {
		t.Fatalf("expected broken draft error in preview modal:\n%s", p.Semantics().String())
	}
}

func TestEveryAgentInstructionsSummaryCardAndNavigation(t *testing.T) {
	m, dir := newInstructionTestModel(t)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "custom.md"), []byte("---\nname: Custom\nenabled: true\norder: 10\n---\nBe clear.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m.openSettings("agents")

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, widget.Scroll(everyAgentSettings(m)))
	}, ggui.Sz(900, 1000))
	defer p.Close()
	p.Frame()

	sem := p.Semantics().String()
	for _, want := range []string{
		T("TeX math in Chat"),
		T("Agent instructions"),
		Tf("%d active", 1),
		T("Manage instructions"),
	} {
		if !strings.Contains(sem, want) {
			t.Fatalf("everyAgentSettings missing %q:\n%s", want, sem)
		}
	}

	// Toggle TeX math OFF via Every agent quick switch.
	sw, ok := p.Semantics().Find(ggui.RoleSwitch, T("TeX math in Chat"))
	if !ok {
		t.Fatalf("missing TeX math in Chat switch:\n%s", sem)
	}
	p.Click(sw.Rect.Center())
	p.Frame()
	if chatTexEnabled(signal.Peek(m.settings.Instructions)) {
		t.Fatal("expected chat-tex disabled after clicking Every agent switch")
	}

	// Toggle back ON -> restores built-in.
	p.Click(sw.Rect.Center())
	p.Frame()
	if !chatTexEnabled(signal.Peek(m.settings.Instructions)) {
		t.Fatal("expected chat-tex re-enabled after second switch click")
	}

	// Click Manage instructions -> navigates to instructions tab.
	manageBtn, ok := p.Semantics().Find(ggui.RoleButton, T("Manage instructions"))
	if !ok {
		t.Fatalf("missing Manage instructions button:\n%s", p.Semantics().String())
	}
	p.Click(manageBtn.Rect.Center())
	p.Frame()
	if got := signal.Peek(m.settings.Section); got != "instructions" {
		t.Fatalf("Manage instructions navigated to %q, want instructions", got)
	}
}

func TestPerAgentInstructionsFoldDeliveryChipsAndJump(t *testing.T) {
	m, dir := newInstructionTestModel(t)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "claude-only.md"), []byte("---\nname: Claude Rule\nenabled: true\norder: 10\nagents: [claude]\nexclude_agents: [claude:reviewer]\n---\nClaude hint.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "codex-only.md"), []byte("---\nname: Codex Rule\nenabled: true\norder: 20\nagents: [codex]\n---\nCodex hint.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m.loadInstructions(true, nil)

	var claudeRow, reviewerRow agentDraft
	for _, r := range signal.Peek(m.settings.AgentDraft) {
		if r.Agent == "claude" && !r.IsProfile {
			claudeRow = r
		}
		if r.Agent == "claude" && r.IsProfile && r.Profile == "reviewer" {
			reviewerRow = r
		}
	}

	// 1. Base claude card: matches TeX math + Claude Rule, does NOT match Codex Rule.
	pg := newAgentPage(m)
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, widget.Scroll(pg.agentCard(claudeRow)))
	}, ggui.Sz(800, 1400))
	defer p.Close()
	p.Frame()

	foldBtn, ok := p.Find(foldName("claude", T("Instructions")))
	if !ok {
		t.Fatalf("missing Instructions fold on claude card:\n%s", p.Semantics().String())
	}
	p.Click(foldBtn.Center())
	p.Settle(time.Second)

	sem := p.Semantics().String()
	for _, want := range []string{
		Tf("Native (%s)", "--append-system-prompt-file"),
		Tf("Open %s instruction", "TeX math in Chat"),
		Tf("Open %s instruction", "Claude Rule"),
		Tf("Preview assembled for %s", "claude"),
	} {
		if !strings.Contains(sem, want) {
			t.Fatalf("expanded claude Instructions fold missing %q:\n%s", want, sem)
		}
	}
	if strings.Contains(sem, "Codex Rule") {
		t.Fatalf("claude Instructions fold should not show Codex Rule:\n%s", sem)
	}

	// Clicking a chip jumps to Instructions tab with that file selected.
	chipBtn, ok := p.Semantics().Find(ggui.RoleButton, Tf("Open %s instruction", "Claude Rule"))
	if !ok {
		t.Fatalf("missing Claude Rule chip button:\n%s", sem)
	}
	p.Click(chipBtn.Rect.Center())
	p.Frame()
	if got := signal.Peek(m.settings.Section); got != "instructions" {
		t.Fatalf("clicking chip navigated to %q, want instructions", got)
	}
	if got := signal.Peek(m.settings.InstructionSelect); got != "claude-only.md" {
		t.Fatalf("InstructionSelect = %q, want claude-only.md", got)
	}

	// Opening Instructions page honors InstructionSelect and selects claude-only.md.
	instPage := newInstructionPage(m)
	openID := signal.Peek(instPage.open)
	if got := instPage.peekDraft(openID).File; got != "claude-only.md" {
		t.Fatalf("newInstructionPage selected %q, want claude-only.md", got)
	}

	// 2. claude:reviewer profile excludes claude-only.md, so only TeX math matches.
	pgProf := newAgentPage(m)
	pProf := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, widget.Scroll(pgProf.profileCard(reviewerRow)))
	}, ggui.Sz(800, 1400))
	defer pProf.Close()
	pProf.Frame()

	profFold, ok := pProf.Find(foldName("claude:reviewer", T("Instructions")))
	if !ok {
		t.Fatalf("missing Instructions fold on claude:reviewer card:\n%s", pProf.Semantics().String())
	}
	pProf.Click(profFold.Center())
	pProf.Settle(time.Second)

	profSem := pProf.Semantics().String()
	if !strings.Contains(profSem, Tf("Open %s instruction", "TeX math in Chat")) {
		t.Fatalf("claude:reviewer should include TeX math in Chat:\n%s", profSem)
	}
	if strings.Contains(profSem, "Claude Rule") {
		t.Fatalf("claude:reviewer excluded claude-only.md, should not appear:\n%s", profSem)
	}
	// Clicking Preview assembled opens the preview dialog for claude:reviewer.
	prevBtn, ok := pProf.Semantics().Find(ggui.RoleButton, Tf("Preview assembled for %s", "claude:reviewer"))
	if !ok {
		t.Fatalf("missing Preview assembled button on claude:reviewer:\n%s", profSem)
	}
	pProf.Click(prevBtn.Rect.Center())
	pProf.Frame()
	if !strings.Contains(pProf.Semantics().String(), T("Assembled instructions preview")) {
		t.Fatalf("Preview assembled did not open preview dialog:\n%s", pProf.Semantics().String())
	}
}

func TestInstructionDeliveryFormatting(t *testing.T) {
	deliveries := []*protocol.InstructionAgentDelivery{
		{Agent: "claude", Delivery: "system", Detail: "--append-system-prompt-file"},
		{Agent: "codex", Delivery: "system", Detail: "developer_instructions"},
		{Agent: "agy", Delivery: "hook", Detail: "SessionStart hook"},
		{Agent: "pi", Delivery: "system", Detail: "--append-system-prompt"},
		{Agent: "opencode", Delivery: "mcp", Detail: "Mako tools (MCP)"},
	}
	for _, tc := range []struct {
		agent string
		want  string
	}{
		{"claude", Tf("Native (%s)", "--append-system-prompt-file")},
		{"codex", Tf("Native (%s)", "developer_instructions")},
		{"agy", Tf("Native (%s)", "SessionStart hook")},
		{"pi", Tf("Native (%s)", "--append-system-prompt")},
		{"opencode", T("Via Mako tools (MCP)")},
		{"unknown-acp", T("Via Mako tools (MCP)")},
	} {
		deliv, detail := agentDeliveryInfo(deliveries, tc.agent)
		if got := formatInstructionDelivery(deliv, detail); got != tc.want {
			t.Errorf("agent %q: delivery = %q, want %q", tc.agent, got, tc.want)
		}
	}
}
