package gui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func takesKeys() bool { return true }

func seedDocTab(m *model, path, content string, preview bool) string {
	id := docTabID("", path)
	signal.Set(m.layout.Docs, map[string]docInfo{
		id: {Node: "", Path: path},
	})
	m.layout.docs[id] = &document{
		text:    ggui.State(content),
		saved:   content,
		preview: ggui.State(preview),
	}
	signal.Set(m.layout.Selected, id)
	return id
}

func TestDocFindInEditorNavigationLiveEditAndEscape(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)
	m := newModel(config.Default(), "")
	content := "alpha haystack one\nbeta haystack two\ngamma haystack three\n"
	id := seedDocTab(m, "/tmp/demo.go", content, false)

	p := ggui.ProbeBuilder(func() ggui.Widget { return docView(m, id, takesKeys) }, ggui.Sz(900, 500))
	defer p.Close()
	p.Frame()

	// Cmd+F opens find bar with "Find in file" accessible field name.
	m.openFind()
	p.Frame()
	if !signal.Peek(m.overlays.FindOpen) {
		t.Fatal("openFind did not open find bar for doc tab")
	}
	if _, ok := p.Semantics().Find(ggui.RoleTextField, "Find in file"); !ok {
		t.Fatalf("find field named 'Find in file' not found:\n%s", p.Semantics().String())
	}

	// Typing query matches 1/3 top-down.
	p.Text("haystack")
	p.Frame()
	if got := p.Semantics().String(); !strings.Contains(got, "1/3") {
		t.Fatalf("expected 1/3 after typing haystack:\n%s", got)
	}
	ed := m.layout.docs[id].editor
	if c := signal.Peek(ed.Caret); c.Line != 1 {
		t.Fatalf("match 1 caret line = %d, want 1", c.Line)
	}

	// Enter steps DOWN to 2/3 (top-to-bottom direction for files).
	p.Key("enter")
	p.Frame()
	if got := p.Semantics().String(); !strings.Contains(got, "2/3") {
		t.Fatalf("expected 2/3 after Enter:\n%s", got)
	}
	if c := signal.Peek(ed.Caret); c.Line != 2 {
		t.Fatalf("match 2 caret line = %d, want 2", c.Line)
	}

	// Cmd+G (stepSearch(+1)) steps to 3/3.
	m.stepSearch(1)
	p.Frame()
	if got := p.Semantics().String(); !strings.Contains(got, "3/3") {
		t.Fatalf("expected 3/3 after stepSearch(+1):\n%s", got)
	}
	if c := signal.Peek(ed.Caret); c.Line != 3 {
		t.Fatalf("match 3 caret line = %d, want 3", c.Line)
	}

	// Shift+Enter in the find field steps UP (3/3 -> 2/3).
	p.Type(ggui.Mods{Shift: true}, ggui.KeyEnter)
	p.Frame()
	if got := p.Semantics().String(); !strings.Contains(got, "2/3") {
		t.Fatalf("expected 2/3 after Shift+Enter:\n%s", got)
	}

	// Cmd+Shift+G (stepSearch(-1)) steps UP to 1/3.
	m.stepSearch(-1)
	p.Frame()
	if got := p.Semantics().String(); !strings.Contains(got, "1/3") {
		t.Fatalf("expected 1/3 after stepSearch(-1):\n%s", got)
	}

	// Next match button steps DOWN to 2/3.
	nextBtn, ok := p.Semantics().Find(ggui.RoleButton, "Next match")
	if !ok {
		t.Fatal("Next match button not found")
	}
	p.Click(nextBtn.Rect.Center())
	p.Frame()
	if got := p.Semantics().String(); !strings.Contains(got, "2/3") {
		t.Fatalf("expected 2/3 after clicking Next match:\n%s", got)
	}

	// Previous match button steps UP to 1/3.
	prevBtn, ok := p.Semantics().Find(ggui.RoleButton, "Previous match")
	if !ok {
		t.Fatal("Previous match button not found")
	}
	p.Click(prevBtn.Rect.Center())
	p.Frame()
	if got := p.Semantics().String(); !strings.Contains(got, "1/3") {
		t.Fatalf("expected 1/3 after clicking Previous match:\n%s", got)
	}

	// Live buffer edit while find is open updates the counter immediately.
	signal.Set(m.layout.docs[id].text, content+"delta haystack four\n")
	p.Frame()
	if got := p.Semantics().String(); !strings.Contains(got, "/4") {
		t.Fatalf("expected live match count /4 after buffer edit:\n%s", got)
	}

	// Escape closes find bar and preserves caret position.
	// Re-focus find input (Previous match click moved focus to the button).
	m.openFind()
	p.Frame()
	beforeCaret := signal.Peek(ed.Caret)
	p.Key("escape")
	p.Frame()
	if signal.Peek(m.overlays.FindOpen) {
		t.Fatal("Escape left find bar open")
	}
	if afterCaret := signal.Peek(ed.Caret); afterCaret.Line != beforeCaret.Line || afterCaret.Col != beforeCaret.Col {
		t.Fatalf("Escape changed caret from %+v to %+v", beforeCaret, afterCaret)
	}
}

func TestDocFindIgnoresNonSearchableDocs(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	for _, tc := range []struct {
		name string
		info docInfo
	}{
		{"binary", docInfo{Path: "/tmp/a.bin", Binary: true}},
		{"loading", docInfo{Path: "/tmp/a.go", Loading: true}},
		{"error", docInfo{Path: "/tmp/a.go", Err: "boom"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newModel(config.Default(), "")
			id := docTabID("", tc.info.Path)
			signal.Set(m.layout.Docs, map[string]docInfo{id: tc.info})
			m.layout.docs[id] = &document{text: ggui.State(""), preview: ggui.State(false)}
			signal.Set(m.layout.Selected, id)
			m.openFind()
			if signal.Peek(m.overlays.FindOpen) {
				t.Fatalf("openFind opened for %s doc", tc.name)
			}
		})
	}
}

func TestDocFindInMarkdownPreviewAndToggleContinuity(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)
	m := newModel(config.Default(), "")
	var b strings.Builder
	b.WriteString("# Tall README\n\n")
	b.WriteString("Top paragraph with needle alpha.\n\n")
	for i := range 32 {
		fmt.Fprintf(&b, "Filler paragraph %d pushing later sections well past 1500 pixels down the page.\n\n", i)
	}
	b.WriteString("## Deep Section\n\n")
	b.WriteString("Second needle beta far below the viewport.\n\n")
	for i := range 25 {
		fmt.Fprintf(&b, "More filler paragraph %d to keep the document multi-screen.\n\n", i)
	}
	b.WriteString("Final needle gamma at the bottom.\n")

	id := seedDocTab(m, "/tmp/README.md", b.String(), true)
	p := ggui.ProbeBuilder(func() ggui.Widget { return docView(m, id, takesKeys) }, ggui.Sz(900, 600))
	defer p.Close()
	p.Frame()

	selected := func() string {
		for _, n := range p.Semantics().All() {
			if n.Role == ggui.RoleText && n.SelEnd > n.SelStart {
				return n.Name
			}
		}
		return ""
	}

	signal.Set(m.overlays.FindText, "needle")
	m.openFind()
	for range 5 {
		p.Frame()
	}
	if got := p.Semantics().String(); !strings.Contains(got, "1/3") {
		t.Fatalf("preview find did not show 1/3:\n%s", got)
	}
	if got := selected(); !strings.Contains(got, "needle alpha") {
		t.Fatalf("preview match 1 selected %q, want needle alpha", got)
	}

	// Step forward to offscreen match 2/3.
	p.Key("enter")
	for range 5 {
		p.Frame()
	}
	if got := p.Semantics().String(); !strings.Contains(got, "2/3") {
		t.Fatalf("preview find did not show 2/3 after Enter:\n%s", got)
	}
	if got := selected(); !strings.Contains(got, "needle beta") {
		t.Fatalf("preview match 2 selected %q, want needle beta", got)
	}
	if off := m.layout.docs[id].mdFind.ScrollOffset(); off <= 200 {
		t.Fatalf("preview did not scroll to offscreen match 2: offset=%v", off)
	}

	// Toggle Preview -> Source Editor while find is open: stays open and
	// immediately highlights matches in codeedit.Editor.
	m.togglePreview(id)
	for range 4 {
		p.Frame()
	}
	if !signal.Peek(m.overlays.FindOpen) {
		t.Fatal("togglePreview closed find bar")
	}
	if got := p.Semantics().String(); !strings.Contains(got, "1/3") {
		t.Fatalf("after toggling to source editor, expected 1/3:\n%s", got)
	}
	ed := m.layout.docs[id].editor
	if c := signal.Peek(ed.Caret); c.Selected != len("needle") {
		t.Fatalf("source editor did not select 'needle' after toggle: caret=%+v", c)
	}

	// Toggle back Source Editor -> Preview: stays open and finds in preview again.
	m.togglePreview(id)
	for range 5 {
		p.Frame()
	}
	if !signal.Peek(m.overlays.FindOpen) {
		t.Fatal("toggling back to preview closed find bar")
	}
	if got := p.Semantics().String(); !strings.Contains(got, "1/3") {
		t.Fatalf("after toggling back to preview, expected 1/3:\n%s", got)
	}
	if got := selected(); !strings.Contains(got, "needle alpha") {
		t.Fatalf("toggled-back preview selected %q, want needle alpha", got)
	}

	// Escape closes find bar cleanly.
	p.Key("escape")
	p.Frame()
	if signal.Peek(m.overlays.FindOpen) {
		t.Fatal("Escape left find bar open in preview")
	}
	if got := selected(); got != "" {
		t.Fatalf("Escape left preview selection active: %q", got)
	}
}

func TestWindowShortcutsAndSecondaryWindowFindOwner(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)
	m := newModel(config.Default(), "")
	id := seedDocTab(m, "/tmp/notes.md", "# Title\n\nalpha beta alpha\n", false)
	secOwner := paneWindowOwner(paneRef{Key: "main", GroupID: 2})

	// Build two probes: main window (owner "") and secondary window (owner secOwner).
	pMain := ggui.ProbeBuilder(func() ggui.Widget { return docViewIn(m, "", id, takesKeys) }, ggui.Sz(700, 400))
	defer pMain.Close()
	var secHost *ggui.Probe
	secHost = ggui.ProbeBuilder(func() ggui.Widget {
		m.bindWindowShortcuts(secHost, secOwner, nil, func() (string, string) { return "main", id })
		return docViewIn(m, secOwner, id, takesKeys)
	}, ggui.Sz(700, 400))
	defer secHost.Close()
	pMain.Frame()
	secHost.Frame()

	// Trigger Cmd+F in secondary window via windowShortcuts.
	signal.Set(m.overlays.FindText, "alpha")
	secHost.Key("cmd+f")
	pMain.Frame()
	secHost.Frame()

	if !signal.Peek(m.overlays.FindOpen) || signal.Peek(m.overlays.FindOwner) != secOwner || signal.Peek(m.overlays.FindTab) != id {
		t.Fatalf("secondary Cmd+F state: open=%v owner=%q tab=%q", signal.Peek(m.overlays.FindOpen), signal.Peek(m.overlays.FindOwner), signal.Peek(m.overlays.FindTab))
	}
	if _, ok := secHost.Semantics().Find(ggui.RoleTextField, "Find in file"); !ok {
		t.Fatalf("secondary window did not show Find in file:\n%s", secHost.Semantics().String())
	}
	if _, ok := pMain.Semantics().Find(ggui.RoleTextField, "Find in file"); ok {
		t.Fatal("main window unexpectedly showed secondary window's find bar")
	}
	if got := secHost.Semantics().String(); !strings.Contains(got, "1/2") {
		t.Fatalf("secondary window find bar expected 1/2:\n%s", got)
	}

	// Cmd+G in secondary window steps to 2/2.
	secHost.Key("cmd+g")
	secHost.Frame()
	if got := secHost.Semantics().String(); !strings.Contains(got, "2/2") {
		t.Fatalf("secondary window Cmd+G expected 2/2:\n%s", got)
	}

	// Cmd+Shift+G in secondary window steps back to 1/2.
	secHost.Key("cmd+shift+g")
	secHost.Frame()
	if got := secHost.Semantics().String(); !strings.Contains(got, "1/2") {
		t.Fatalf("secondary window Cmd+Shift+G expected 1/2:\n%s", got)
	}

	// Cmd+Shift+V in secondary window toggles Markdown preview while keeping find open.
	secHost.Key("cmd+shift+v")
	for range 4 {
		secHost.Frame()
	}
	if !signal.Peek(m.layout.docs[id].preview) {
		t.Fatal("secondary window Cmd+Shift+V did not toggle Markdown preview")
	}
	if !signal.Peek(m.overlays.FindOpen) {
		t.Fatal("secondary window Cmd+Shift+V closed find bar")
	}
}

func TestDocTabMenuFindOpensFindBarAndWorksWithLinkMenu(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Name: "local", Revision: protocol.Revision}})
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "local", Name: "local", Revision: protocol.Revision}})

	webDest := "https://example.com/guide"
	mdPath := "/work/proj/README.md"
	id := docTabID("local", mdPath)
	signal.Set(m.layout.Docs, map[string]docInfo{
		id: {Node: "local", Path: mdPath, Root: fileRoot{Node: "local", Path: "/work/proj"}},
	})
	m.layout.docs[id] = &document{
		text:    ggui.State("# Guide\n\nSee [guide](" + webDest + ") for needle alpha and needle beta.\n"),
		saved:   "",
		preview: ggui.State(true),
	}
	m.showTab(id)

	// 1. Main window: right-click docTab -> "Find…" opens docFindBar over Markdown preview,
	// finds text in the link-bearing paragraph, AND right-clicking the link opens LinkMenu.
	pMain := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Column(
			ggui.Reactive(func() ggui.Widget {
				d, ok := signal.Get(m.layout.Docs)[id]
				if !ok {
					return widget.EmptyBox()
				}
				return docTab(m, id, d, true, true)
			}),
			widget.Expanded(docViewIn(m, "", id, takesKeys)),
		).Stretch()
	}, ggui.Sz(900, 500))
	defer pMain.Close()
	pMain.Frame()

	tabNode, ok := pMain.Find("README.md")
	if !ok {
		t.Fatalf("README.md tab not found:\n%s", pMain.Semantics())
	}
	pMain.ClickButton(tabNode.Center(), ggui.MouseButtonRight)
	pMain.Frame()
	clickMenuItem(t, pMain, "Find…")
	for range 3 {
		pMain.Frame()
	}

	if !signal.Peek(m.overlays.FindOpen) || signal.Peek(m.overlays.FindOwner) != "" || signal.Peek(m.overlays.FindTab) != id {
		t.Fatalf("main tab menu Find… state: open=%v owner=%q tab=%q", signal.Peek(m.overlays.FindOpen), signal.Peek(m.overlays.FindOwner), signal.Peek(m.overlays.FindTab))
	}
	if _, ok := pMain.Semantics().Find(ggui.RoleTextField, "Find in file"); !ok {
		t.Fatalf("docTabMenu Find… did not mount Find in file bar:\n%s", pMain.Semantics())
	}
	pMain.Text("needle")
	for range 4 {
		pMain.Frame()
	}
	if got := pMain.Semantics().String(); !strings.Contains(got, "1/2") {
		t.Fatalf("expected 1/2 in Markdown preview after typing needle:\n%s", got)
	}

	// Right-click the inline link inside PageWithFind while find bar is open.
	linkNode, ok := pMain.Semantics().Find(ggui.RoleLink, webDest)
	if !ok {
		t.Fatalf("link %q not found in Markdown preview:\n%s", webDest, pMain.Semantics())
	}
	pMain.ClickButton(linkNode.Rect.Center(), ggui.MouseButtonRight)
	pMain.Frame()
	if _, ok := pMain.Semantics().Find(ggui.RoleMenuItem, "Copy link"); !ok {
		t.Fatalf("link context menu did not open in PageWithFind:\n%s", pMain.Semantics())
	}
	clickMenuItem(t, pMain, "Copy link")
	if got := pMain.Clipboard().Read(); got != webDest {
		t.Fatalf("Copy link clipboard = %q, want %q", got, webDest)
	}

	// Close find in main window before testing secondary window.
	m.closeFindIn("")
	pMain.Frame()

	// 2. Secondary detached pane window: right-click docTab in keyedPaneTabBar -> "Find…"
	// opens docFindBar owned by the secondary window (and NOT the main window).
	secRef := paneRef{Key: m.ws.layoutKey, GroupID: 1}
	secOwner := paneWindowOwner(secRef)
	group := paneGroupForKey(m, m.ws.layoutKey, 1)
	pSec := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, widget.Column(
			keyedPaneTabBar(m, m.ws.layoutKey, 1, group, true, func() {}, nil, nil),
			widget.Expanded(docViewIn(m, secOwner, id, takesKeys)),
		).Stretch())
	}, ggui.Sz(900, 500))
	defer pSec.Close()
	pSec.Frame()

	secTab, ok := pSec.Find("README.md")
	if !ok {
		t.Fatalf("README.md tab not found in secondary tab bar:\n%s", pSec.Semantics())
	}
	pSec.ClickButton(secTab.Center(), ggui.MouseButtonRight)
	pSec.Frame()
	clickMenuItem(t, pSec, "Find…")
	for range 4 {
		pSec.Frame()
	}
	pMain.Frame()

	if !signal.Peek(m.overlays.FindOpen) || signal.Peek(m.overlays.FindOwner) != secOwner || signal.Peek(m.overlays.FindTab) != id {
		t.Fatalf("secondary tab menu Find… state: open=%v owner=%q tab=%q", signal.Peek(m.overlays.FindOpen), signal.Peek(m.overlays.FindOwner), signal.Peek(m.overlays.FindTab))
	}
	if _, ok := pSec.Semantics().Find(ggui.RoleTextField, "Find in file"); !ok {
		t.Fatalf("secondary docTabMenu Find… did not mount Find in file:\n%s", pSec.Semantics())
	}
	if _, ok := pMain.Semantics().Find(ggui.RoleTextField, "Find in file"); ok {
		t.Fatal("main window unexpectedly mounted secondary window's find bar")
	}
}

func TestDocFindClearsStateOnTabClose(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)
	m := newModel(config.Default(), "")
	path := "/tmp/closeme.go"
	content := "alpha needle beta\n"
	id := seedDocTab(m, path, content, false)
	m.showTab(id)

	var p *ggui.Probe
	p = ggui.ProbeBuilder(func() ggui.Widget {
		bindShortcuts(p, m)
		return ggui.Reactive(func() ggui.Widget {
			if _, ok := signal.Get(m.layout.Docs)[id]; !ok {
				return widget.EmptyBox()
			}
			return docView(m, id, takesKeys)
		})
	}, ggui.Sz(800, 400))
	defer p.Close()
	p.Frame()

	// Open find on the doc tab and match text.
	m.openFind()
	p.Frame()
	p.Text("needle")
	p.Frame()
	if !signal.Peek(m.overlays.FindOpen) || signal.Peek(m.overlays.FindTab) != id || signal.Peek(m.overlays.FindOwner) != "" {
		t.Fatalf("unexpected open find state: open=%v tab=%q owner=%q",
			signal.Peek(m.overlays.FindOpen), signal.Peek(m.overlays.FindTab), signal.Peek(m.overlays.FindOwner))
	}
	if got := p.Semantics().String(); !strings.Contains(got, "1/1") {
		t.Fatalf("expected 1/1 match before close:\n%s", got)
	}

	// Close the doc tab: find state must clear completely.
	m.closeDoc(id)
	p.Frame()
	if signal.Peek(m.overlays.FindOpen) || signal.Peek(m.overlays.FindTab) != "" || signal.Peek(m.overlays.FindOwner) != "" || m.overlays.findStep != nil {
		t.Fatalf("find state leaked after closeDoc: open=%v tab=%q owner=%q stepNil=%v",
			signal.Peek(m.overlays.FindOpen), signal.Peek(m.overlays.FindTab), signal.Peek(m.overlays.FindOwner), m.overlays.findStep == nil)
	}

	// Escape must work normally afterwards (e.g. leaving Settings returns to workspace).
	signal.Set(m.settings.Page, "settings")
	p.Frame()
	p.Key("escape")
	p.Frame()
	if got := signal.Peek(m.settings.Page); got != "workspace" {
		t.Fatalf("Escape after closing doc tab left Page=%q, want %q", got, "workspace")
	}

	// Reopening the exact same file must not resurrect the find bar.
	id2 := seedDocTab(m, path, content, false)
	if id2 != id {
		t.Fatalf("reopened doc ID = %q, want %q", id2, id)
	}
	m.showTab(id2)
	p.Frame()
	if signal.Peek(m.overlays.FindOpen) {
		t.Fatal("reopening the same file unexpectedly left FindOpen == true")
	}
	if _, ok := p.Semantics().Find(ggui.RoleTextField, "Find in file"); ok {
		t.Fatal("reopening the same file unexpectedly showed the find bar")
	}

	// Legacy fallback target (FindTab == "" && FindOwner == "" && Selected == id)
	// also clears before closeTab changes m.Selected.
	signal.Set(m.overlays.FindOwner, "")
	signal.Set(m.overlays.FindTab, "")
	signal.Set(m.overlays.FindOpen, true)
	m.closeDoc(id2)
	if signal.Peek(m.overlays.FindOpen) || signal.Peek(m.overlays.FindTab) != "" || signal.Peek(m.overlays.FindOwner) != "" {
		t.Fatalf("fallback find state leaked after closeDoc: open=%v tab=%q owner=%q",
			signal.Peek(m.overlays.FindOpen), signal.Peek(m.overlays.FindTab), signal.Peek(m.overlays.FindOwner))
	}
}
