package gui

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/agentspec"
	instructions "github.com/ironpark/mako/internal/agent/instructions/spec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func newInstructionTestModel(t *testing.T) (*model, string) {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	d, cfg := startTestMetaDaemon(t, func(c *config.Config) {
		c.Agents = map[string]agentspec.Agent{
			"claude": {
				Command: []string{"claude"},
				Profiles: []agentspec.Profile{
					{Name: "reviewer"},
				},
			},
			"codex": {Command: []string{"codex"}},
		}
	})
	m := newModel(cfg, d.Socket())
	m.link.setEmbedded(d.Socket())
	m.link.setLinked(true)
	signal.Set(m.sessions.Conn, connState{OK: true, Self: d.Self()})
	signal.Set(m.sessions.Nodes, []*protocol.Node{d.Self()})
	signal.Set(m.sessions.Agents, []string{"claude", "claude:reviewer", "codex", "agy"})
	t.Cleanup(func() { m.link.hangUp() })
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

	files, broken := instructions.LoadDirStatic(dir)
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

func TestInstructionSavePreservesInFlightEditsAndUsesAtomicFields(t *testing.T) {
	saveStarted := make(chan *protocol.SaveInstruction, 4)
	releaseSave := make(chan struct{}, 4)

	var (
		mu       sync.Mutex
		savedReq []*protocol.SaveInstruction
		items    = []*protocol.InstructionInfo{
			{
				File:    instructions.BuiltinChatTex,
				Name:    "TeX math in Chat",
				Enabled: true,
				Builtin: true,
				Content: instructions.BuiltinSource(instructions.BuiltinChatTex),
			},
		}
	)

	m, run := answeredModel(t, func(a asked) {
		switch a.Type() {
		case protocol.TypeListInstructions:
			mu.Lock()
			list := slices.Clone(items)
			mu.Unlock()
			a.reply(protocol.TypeInstructions, &protocol.Instructions{
				Items:      list,
				Deliveries: defaultInstructionDeliveries(),
			})
		case protocol.TypeSaveInstruction:
			req := proto.Clone(a.GetSaveInstruction()).(*protocol.SaveInstruction)
			saveStarted <- req
			<-releaseSave
			mu.Lock()
			savedReq = append(savedReq, req)
			item := &protocol.InstructionInfo{
				File:    req.GetFile(),
				Name:    instructions.Stem(req.GetFile()),
				Enabled: true,
				Content: slices.Clone(req.GetContent()),
				Path:    "/tmp/instructions/" + req.GetFile(),
			}
			items = slices.DeleteFunc(items, func(it *protocol.InstructionInfo) bool {
				return it.GetFile() == req.GetFile() || (req.GetReplaceFile() != "" && it.GetFile() == req.GetReplaceFile())
			})
			items = append(items, item)
			mu.Unlock()
			a.reply(protocol.TypeInstructionSaved, &protocol.InstructionSaved{Item: item})
		}
	})

	pg := newInstructionPage(m)
	run("initial list", func() bool { return !signal.Peek(pg.loading) && len(signal.Peek(pg.drafts)) == 1 })

	// 1. Create a new draft and start saving it.
	id := pg.addNew()
	pg.update(id, func(d *instructionDraft) {
		d.Name = "Alpha"
		d.Stem = "alpha"
		d.AutoStem = false
		d.Body = "Submitted body v1"
	})
	pg.save(id)

	// Wait until SaveInstruction is in flight.
	req1 := <-saveStarted
	if req1.GetFile() != "alpha.md" || !req1.GetCreateOnly() || req1.GetReplaceFile() != "" {
		t.Fatalf("create SaveInstruction = (file=%q createOnly=%v replace=%q), want (alpha.md, true, \"\")",
			req1.GetFile(), req1.GetCreateOnly(), req1.GetReplaceFile())
	}

	// Edit body, name, and stem while the RPC is in flight.
	pg.update(id, func(d *instructionDraft) {
		d.Name = "Alpha v2"
		d.Stem = "alpha-v2"
		d.Body = "In-flight body v2"
	})

	// Release RPC and wait for save + post-save refresh to finish.
	releaseSave <- struct{}{}
	run("save complete", func() bool {
		return !pg.peekDraft(id).Saving && !signal.Peek(m.settings.InstructionsLoading)
	})

	cur := pg.peekDraft(id)
	if cur.File != "alpha.md" {
		t.Fatalf("cur.File = %q, want alpha.md", cur.File)
	}
	if cur.Body != "In-flight body v2" || cur.Name != "Alpha v2" || cur.Stem != "alpha-v2" {
		t.Fatalf("in-flight edits lost: %+v", cur.instructionFields)
	}
	if cur.Saved.Body != "Submitted body v1" || cur.Saved.Name != "Alpha" || cur.Saved.Stem != "alpha" {
		t.Fatalf("cur.Saved = %+v, want submitted v1 fields", cur.Saved)
	}
	if !cur.edited() {
		t.Fatal("draft with in-flight edits should remain marked edited after save completes")
	}

	// 2. Saving again performs an atomic rename with CreateOnly=true and ReplaceFile="alpha.md".
	pg.save(id)
	req2 := <-saveStarted
	if req2.GetFile() != "alpha-v2.md" || !req2.GetCreateOnly() || req2.GetReplaceFile() != "alpha.md" {
		t.Fatalf("rename SaveInstruction = (file=%q createOnly=%v replace=%q), want (alpha-v2.md, true, alpha.md)",
			req2.GetFile(), req2.GetCreateOnly(), req2.GetReplaceFile())
	}
	releaseSave <- struct{}{}
	run("rename save complete", func() bool {
		return !pg.peekDraft(id).Saving && !signal.Peek(m.settings.InstructionsLoading)
	})
	if cur = pg.peekDraft(id); cur.File != "alpha-v2.md" || cur.edited() {
		t.Fatalf("after rename save: File=%q edited=%v", cur.File, cur.edited())
	}
}

func TestInstructionLoadFalsePreservesDirtySiblingDrafts(t *testing.T) {
	var (
		mu         sync.Mutex
		texEnabled = true
		notePath   = "/old/notes.md"
	)

	m, run := answeredModel(t, func(a asked) {
		if a.Type() != protocol.TypeListInstructions {
			return
		}
		mu.Lock()
		en := texEnabled
		np := notePath
		mu.Unlock()
		a.reply(protocol.TypeInstructions, &protocol.Instructions{
			Items: []*protocol.InstructionInfo{
				{
					File:       instructions.BuiltinChatTex,
					Name:       "TeX math in Chat",
					Enabled:    en,
					Builtin:    true,
					Overridden: !en,
					Content:    instructions.Format(&instructions.Instruction{Filename: instructions.BuiltinChatTex, Name: "TeX math in Chat", Enabled: en, Body: "TeX body"}),
				},
				{
					File:    "notes.md",
					Name:    "Notes",
					Enabled: true,
					Path:    np,
					Content: []byte("---\nname: Notes\nenabled: true\norder: 10\n---\nSaved body.\n"),
				},
			},
			Deliveries: defaultInstructionDeliveries(),
		})
	})

	pg := newInstructionPage(m)
	run("initial load", func() bool { return !signal.Peek(pg.loading) && len(signal.Peek(pg.drafts)) == 2 })

	var notesID int
	for _, d := range signal.Peek(pg.drafts) {
		if d.File == "notes.md" {
			notesID = d.ID
		}
	}
	if notesID == 0 {
		t.Fatal("notes.md draft not found")
	}

	// Make unsaved edits on notes.md and also open a brand-new unsaved draft.
	pg.update(notesID, func(d *instructionDraft) {
		d.Body = "Unsaved local sibling edit"
		d.Err = "local validation note"
	})
	unsavedID := pg.addNew()
	pg.update(unsavedID, func(d *instructionDraft) {
		d.Body = "Brand new draft body"
	})

	// Simulate external update to chat-tex and metadata update to notes.md, then reload(false).
	mu.Lock()
	texEnabled = false
	notePath = "/new/notes.md"
	mu.Unlock()

	pg.load(false)
	run("reload false", func() bool { return !signal.Peek(pg.loading) })

	notes := pg.peekDraft(notesID)
	if notes.Body != "Unsaved local sibling edit" || notes.Err != "local validation note" || !notes.edited() {
		t.Fatalf("load(false) discarded dirty sibling edits: %+v", notes)
	}
	if notes.Path != "/new/notes.md" {
		t.Fatalf("load(false) did not refresh metadata Path: got %q", notes.Path)
	}
	if got := pg.peekDraft(unsavedID); got.Body != "Brand new draft body" {
		t.Fatalf("load(false) discarded new unsaved draft: %+v", got)
	}
	for _, d := range signal.Peek(pg.drafts) {
		if d.File == instructions.BuiltinChatTex && d.Enabled {
			t.Fatal("expected clean built-in draft to refresh Enabled=false")
		}
	}
}

func TestInstructionBrokenFilenameCollisionBlocked(t *testing.T) {
	var saveCalls atomic.Int32
	m, run := answeredModel(t, func(a asked) {
		switch a.Type() {
		case protocol.TypeListInstructions:
			a.reply(protocol.TypeInstructions, &protocol.Instructions{
				Items: []*protocol.InstructionInfo{
					{
						File:    "good.md",
						Name:    "Good",
						Enabled: true,
						Content: []byte("---\nname: Good\nenabled: true\n---\nHello.\n"),
					},
					{
						File:       "broken.md",
						Name:       "broken",
						ParseError: "yaml parse error",
					},
				},
				Deliveries: defaultInstructionDeliveries(),
			})
		case protocol.TypeSaveInstruction:
			saveCalls.Add(1)
			a.reply(protocol.TypeInstructionSaved, &protocol.InstructionSaved{})
		}
	})

	pg := newInstructionPage(m)
	run("initial load", func() bool { return !signal.Peek(pg.loading) && len(signal.Peek(pg.broken)) == 1 })

	// 1. New draft colliding with broken.md is blocked locally.
	newID := pg.addNew()
	pg.update(newID, func(d *instructionDraft) {
		d.Stem = "broken"
		d.AutoStem = false
		d.Body = "Trying to overwrite broken."
	})
	pg.save(newID)
	if errText := pg.peekDraft(newID).Err; !strings.Contains(errText, "broken.md") {
		t.Fatalf("expected broken filename collision error, got %q", errText)
	}

	// 2. Renaming an existing draft onto broken.md is also blocked.
	var goodID int
	for _, d := range signal.Peek(pg.drafts) {
		if d.File == "good.md" {
			goodID = d.ID
		}
	}
	pg.update(goodID, func(d *instructionDraft) { d.Stem = "broken" })
	pg.save(goodID)
	if errText := pg.peekDraft(goodID).Err; !strings.Contains(errText, "broken.md") {
		t.Fatalf("expected rename collision error against broken.md, got %q", errText)
	}
	if saveCalls.Load() != 0 {
		t.Fatalf("expected 0 SaveInstruction RPCs on broken filename collision, got %d", saveCalls.Load())
	}
}

func TestInstructionTexToggleDisabledWhenBrokenOrUnloadedAndUsesSetEnabled(t *testing.T) {
	var (
		mu          sync.Mutex
		saveReqs    []*protocol.SaveInstruction
		deleteCalls atomic.Int32
		texBroken   = true
		texEnabled  = true
	)
	listGate := make(chan struct{})

	m, run := answeredModel(t, func(a asked) {
		switch a.Type() {
		case protocol.TypeListInstructions:
			<-listGate
			mu.Lock()
			broken := texBroken
			en := texEnabled
			mu.Unlock()
			it := &protocol.InstructionInfo{
				File:    instructions.BuiltinChatTex,
				Name:    "TeX math in Chat",
				Enabled: en,
				Builtin: true,
			}
			if broken {
				it.Overridden = true
				it.ParseError = "invalid frontmatter"
			} else {
				it.Overridden = !en
				it.Content = instructions.BuiltinSource(instructions.BuiltinChatTex)
			}
			a.reply(protocol.TypeInstructions, &protocol.Instructions{
				Items:      []*protocol.InstructionInfo{it},
				Deliveries: defaultInstructionDeliveries(),
			})
		case protocol.TypeSaveInstruction:
			req := proto.Clone(a.GetSaveInstruction()).(*protocol.SaveInstruction)
			mu.Lock()
			saveReqs = append(saveReqs, req)
			if req.SetEnabled != nil {
				texEnabled = req.GetSetEnabled()
			}
			mu.Unlock()
			a.reply(protocol.TypeInstructionSaved, &protocol.InstructionSaved{})
		case protocol.TypeDeleteInstruction:
			deleteCalls.Add(1)
			a.reply(protocol.TypeInstructionDeleted, &protocol.InstructionDeleted{})
		}
	})

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, widget.Scroll(instructionsSummaryCard(m)))
	}, ggui.Sz(800, 400))
	defer p.Close()
	p.Frame()

	// 1. Before InstructionsLoaded becomes true, the TeX switch must be disabled.
	sw, ok := p.Semantics().Find(ggui.RoleSwitch, T("TeX math in Chat"))
	if !ok {
		t.Fatalf("missing TeX switch:\n%s", p.Semantics().String())
	}
	if !sw.Disabled {
		t.Fatal("expected TeX switch disabled while !InstructionsLoaded")
	}
	p.Click(sw.Rect.Center())
	p.Frame()

	// 2. Load completes with chat-tex.md broken (ParseError != ""): switch must STAY disabled.
	close(listGate)
	run("broken load", func() bool { return signal.Peek(m.settings.InstructionsLoaded) })
	p.Frame()
	sw, ok = p.Semantics().Find(ggui.RoleSwitch, T("TeX math in Chat"))
	if !ok || !sw.Disabled {
		t.Fatalf("expected TeX switch disabled on broken override, found=%v disabled=%v", ok, sw.Disabled)
	}
	p.Click(sw.Rect.Center())
	p.Frame()
	mu.Lock()
	nSaves := len(saveReqs)
	mu.Unlock()
	if nSaves != 0 || deleteCalls.Load() != 0 {
		t.Fatalf("clicking disabled broken TeX switch sent RPCs: saves=%d deletes=%d", nSaves, deleteCalls.Load())
	}

	// 3. Once chat-tex.md is healthy, toggling OFF and ON calls SaveInstruction(SetEnabled) (never DeleteInstruction).
	mu.Lock()
	texBroken = false
	mu.Unlock()
	m.loadInstructions(true, nil)
	run("healthy load", func() bool {
		return !signal.Peek(m.settings.InstructionsLoading) && !chatTexBroken(signal.Peek(m.settings.Instructions))
	})
	p.Frame()
	sw, ok = p.Semantics().Find(ggui.RoleSwitch, T("TeX math in Chat"))
	if !ok || sw.Disabled {
		t.Fatalf("expected TeX switch enabled when healthy, found=%v disabled=%v", ok, sw.Disabled)
	}

	p.Click(sw.Rect.Center())
	run("toggle off", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(saveReqs) == 1 && !signal.Peek(m.settings.InstructionsLoading) && !chatTexEnabled(signal.Peek(m.settings.Instructions))
	})
	p.Frame()

	p.Click(sw.Rect.Center())
	run("toggle on", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(saveReqs) == 2 && !signal.Peek(m.settings.InstructionsLoading) && chatTexEnabled(signal.Peek(m.settings.Instructions))
	})

	mu.Lock()
	defer mu.Unlock()
	if deleteCalls.Load() != 0 {
		t.Fatalf("expected 0 DeleteInstruction calls from toggle, got %d", deleteCalls.Load())
	}
	if saveReqs[0].SetEnabled == nil || saveReqs[0].GetSetEnabled() != false || len(saveReqs[0].GetContent()) != 0 {
		t.Fatalf("toggle OFF req = %+v, want SetEnabled=false and empty Content", saveReqs[0])
	}
	if saveReqs[1].SetEnabled == nil || saveReqs[1].GetSetEnabled() != true || len(saveReqs[1].GetContent()) != 0 {
		t.Fatalf("toggle ON req = %+v, want SetEnabled=true and empty Content", saveReqs[1])
	}
}

func TestInstructionDelayedChipNavigationSelectsRightFile(t *testing.T) {
	listGate := make(chan struct{})
	m, run := answeredModel(t, func(a asked) {
		if a.Type() != protocol.TypeListInstructions {
			return
		}
		<-listGate
		a.reply(protocol.TypeInstructions, &protocol.Instructions{
			Items: []*protocol.InstructionInfo{
				{
					File:    instructions.BuiltinChatTex,
					Name:    "TeX math in Chat",
					Enabled: true,
					Builtin: true,
					Content: instructions.BuiltinSource(instructions.BuiltinChatTex),
				},
				{
					File:    "claude-only.md",
					Name:    "Claude Rule",
					Enabled: true,
					Content: []byte("---\nname: Claude Rule\nenabled: true\norder: 10\n---\nUnique Claude Body Marker.\n"),
				},
			},
			Deliveries: defaultInstructionDeliveries(),
		})
	})

	// Chip click sets InstructionSelect before the Instructions tab mounts.
	m.openInstruction("claude-only.md")

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, widget.Scroll(instructionSettings(m)))
	}, ggui.Sz(1200, 1000))
	defer p.Close()
	p.Frame()

	// While drafts are still loading/empty, InstructionSelect MUST NOT be cleared.
	if got := signal.Peek(m.settings.InstructionSelect); got != "claude-only.md" {
		t.Fatalf("InstructionSelect cleared prematurely while loading: got %q, want claude-only.md", got)
	}

	// Complete the async ListInstructions RPC.
	close(listGate)
	run("delayed load", func() bool {
		return signal.Peek(m.settings.InstructionsLoaded) && signal.Peek(m.settings.InstructionSelect) == ""
	})
	p.Frame()

	sem := p.Semantics().String()
	if !strings.Contains(sem, "(claude-only.md)") {
		t.Fatalf("delayed chip navigation did not select claude-only.md:\n%s", sem)
	}
}

func TestInstructionRenamePreviewPassesReplaceFile(t *testing.T) {
	previewReqs := make(chan *protocol.PreviewInstructions, 4)

	m, run := answeredModel(t, func(a asked) {
		switch a.Type() {
		case protocol.TypeListInstructions:
			a.reply(protocol.TypeInstructions, &protocol.Instructions{
				Items: []*protocol.InstructionInfo{
					{
						File:    "old-rule.md",
						Name:    "Old Rule",
						Enabled: true,
						Content: []byte("---\nname: Old Rule\nenabled: true\norder: 10\n---\nRule text.\n"),
					},
				},
				Deliveries: defaultInstructionDeliveries(),
			})
		case protocol.TypePreviewInstructions:
			req := proto.Clone(a.GetPreviewInstructions()).(*protocol.PreviewInstructions)
			previewReqs <- req
			a.reply(protocol.TypeInstructionPreview, &protocol.InstructionPreview{
				Delivery: "system",
				Sections: []*protocol.InstructionPreviewSection{
					{Layer: "user", Id: req.GetDraftFile(), Name: "Renamed Rule", Text: "Rule text."},
				},
			})
		}
	})

	pg := newInstructionPage(m)
	run("initial load", func() bool { return !signal.Peek(pg.loading) && len(signal.Peek(pg.drafts)) == 1 })
	id := signal.Peek(pg.drafts)[0].ID

	// Rename draft stem before saving.
	pg.update(id, func(d *instructionDraft) {
		d.Stem = "new-rule"
		d.Name = "Renamed Rule"
	})

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, widget.Scroll(instructionEditorDetail(m, pg, id)))
	}, ggui.Sz(1000, 1200))
	defer p.Close()
	p.Frame()

	prevBtn, ok := p.Semantics().Find(ggui.RoleButton, T("Preview assembled"))
	if !ok {
		t.Fatalf("missing Preview assembled button:\n%s", p.Semantics().String())
	}
	p.Click(prevBtn.Rect.Center())

	req := <-previewReqs
	if req.GetDraftFile() != "new-rule.md" || req.GetReplaceFile() != "old-rule.md" {
		t.Fatalf("PreviewInstructions = (draftFile=%q replaceFile=%q), want (new-rule.md, old-rule.md)",
			req.GetDraftFile(), req.GetReplaceFile())
	}
	run("preview done", func() bool { return !signal.Peek(pg.preview.loading) && signal.Peek(pg.preview.result) != nil })
}

func TestInstructionLoadCoalescingConfigRefreshAndAsyncUnlinked(t *testing.T) {
	// 1. Overlapping forced refresh coalesces callbacks so earlier callers are never stranded.
	req1Started := make(chan struct{})
	req1Release := make(chan struct{})
	req2Release := make(chan struct{})
	var listCall atomic.Int32
	m, run := answeredModel(t, func(a asked) {
		if a.Type() != protocol.TypeListInstructions {
			return
		}
		n := int(listCall.Add(1))
		switch n {
		case 1:
			close(req1Started)
			<-req1Release
		case 2:
			<-req2Release
		}
		a.reply(protocol.TypeInstructions, &protocol.Instructions{
			Items: []*protocol.InstructionInfo{
				{
					File:    instructions.BuiltinChatTex,
					Name:    "TeX math in Chat",
					Enabled: n >= 2,
					Builtin: true,
					Content: instructions.BuiltinSource(instructions.BuiltinChatTex),
				},
			},
			Deliveries: defaultInstructionDeliveries(),
		})
	})

	var cb1Called, cb2Called bool
	var cb1Enabled bool
	m.loadInstructions(true, func(res *protocol.Instructions, err error) {
		cb1Called = true
		if err == nil {
			cb1Enabled = chatTexEnabled(res.GetItems())
		}
	})
	<-req1Started
	// Second forced refresh supersedes the first while first is still in flight.
	m.loadInstructions(true, func(_ *protocol.Instructions, _ error) {
		cb2Called = true
	})

	// Release first (stale) then second (latest).
	close(req1Release)
	close(req2Release)
	run("coalesced callbacks", func() bool { return cb1Called && cb2Called })
	if !cb1Enabled {
		t.Fatal("expected earlier coalesced callback to receive the latest snapshot")
	}

	// 2. reloadSyncedConfig refreshes m.settings.Instructions when loaded.
	beforeCalls := listCall.Load()
	beforeSeq := signal.Peek(m.settings.InstructionsSeq)
	m.reloadSyncedConfig()
	run("config refresh", func() bool { return signal.Peek(m.settings.InstructionsSeq) > beforeSeq })
	if listCall.Load() <= beforeCalls {
		t.Fatal("expected reloadSyncedConfig to trigger ListInstructions refresh")
	}

	// 3. Unlinked loadInstructions with m.post != nil runs off-thread and delivers via m.post.
	t.Setenv("MAKO_HOME", t.TempDir())
	unlinked := newModel(config.Default(), "")
	uiCh := make(chan func(), 16)
	unlinked.post = func(fn func()) { uiCh <- fn }
	unlinked.loadInstructions(true, nil)
	if signal.Peek(unlinked.settings.InstructionsLoaded) {
		t.Fatal("unlinked loadInstructions ran synchronously on UI thread instead of posting asynchronously")
	}
	if !signal.Peek(unlinked.settings.InstructionsLoading) {
		t.Fatal("expected InstructionsLoading=true while unlinked snapshot runs in background")
	}
	select {
	case fn := <-uiCh:
		fn()
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for background unlinked snapshot")
	}
	if !signal.Peek(unlinked.settings.InstructionsLoaded) || signal.Peek(unlinked.settings.InstructionsLoading) {
		t.Fatalf("after posted unlinked snapshot: loaded=%v loading=%v",
			signal.Peek(unlinked.settings.InstructionsLoaded), signal.Peek(unlinked.settings.InstructionsLoading))
	}
}
