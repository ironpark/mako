package gui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// testFileURL builds a properly formatted and percent-escaped file:// URI on
// every OS, including file:///C:/... on Windows.
func testFileURL(p string) string {
	slashed := filepath.ToSlash(p)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	parts := strings.Split(slashed, "/")
	for i, part := range parts {
		if i == 1 && len(part) == 2 && part[1] == ':' {
			continue // keep Windows drive colon unescaped
		}
		parts[i] = url.PathEscape(part)
	}
	return "file://" + strings.Join(parts, "/")
}

func linkCenterOf(t *testing.T, p *ggui.Probe, dest string) ggui.Point {
	t.Helper()
	n, ok := p.Semantics().Find(ggui.RoleLink, dest)
	if !ok {
		t.Fatalf("link %q not found", dest)
	}
	return ggui.Pt(n.Rect.Origin.X+n.Rect.Size.W/2, n.Rect.Origin.Y+n.Rect.Size.H/2)
}

func testCmdMods() ggui.Mods {
	if runtime.GOOS == "darwin" {
		return ggui.Mods{Meta: true}
	}
	return ggui.Mods{Ctrl: true}
}

func TestChatFileLinkOpensInTabAndCmdClickOpensExternally(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	project := t.TempDir()
	goFile := filepath.Join(project, "main.go")
	mdFile := filepath.Join(project, "docs", "notes.md")
	spacedFile := filepath.Join(project, "docs", "my notes.md")
	hashFile := filepath.Join(project, "docs", "file#L5.md")
	subDir := filepath.Join(project, "docs")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(goFile, []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mdFile, []byte("# Notes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(spacedFile, []byte("# Spaced\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hashFile, []byte("# Hash\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	m := newModel(config.Default(), "")
	m.post = func(fn func()) { fn() }
	var external []string
	m.openExternalURL = func(raw string) error {
		external = append(external, raw)
		return nil
	}

	host := pageHost{
		m:   m,
		id:  "sess-1",
		doc: docInfo{Node: "", Path: joinPath(project, "conversation.md")},
	}

	goURL := testFileURL(goFile) + "#L42-L50"
	mdURL := testFileURL(mdFile)
	relURL := "docs/notes.md#L7"
	relHeadingURL := "docs/notes.md#section"
	relSpacedURL := "docs/my%20notes.md#L7"
	relHashURL := "docs/file%23L5.md"
	webURL := "https://example.com/docs"
	dirURL := testFileURL(subDir)
	badAuthURL := "file://remote-host/etc/passwd"

	src := strings.Join([]string{
		"Links:",
		"[main.go](" + goURL + ")",
		"[notes.md](" + mdURL + ")",
		"[rel](" + relURL + ")",
		"[heading](" + relHeadingURL + ")",
		"[spaced](" + relSpacedURL + ")",
		"[hash](" + relHashURL + ")",
		"[web](" + webURL + ")",
		"[dir](" + dirURL + ")",
		"[bad](" + badAuthURL + ")",
	}, " ") + "\n"
	p := ggui.NewProbe(mdview.Column(host, src), ggui.Sz(1200, 240))
	defer p.Close()
	p.Frame()

	cmdMods := testCmdMods()

	// 1. Plain click on file:// source code link opens a Mako tab at line 42 (no OS open).
	p.Click(linkCenterOf(t, p, goURL))
	p.Frame()
	goTab := docTabID("", goFile)
	if !slices.Contains(m.layout.peekTabs(), goTab) {
		t.Fatalf("plain click on %s did not open tab %q (tabs=%v)", goURL, goTab, m.layout.peekTabs())
	}
	if doc := m.layout.docs[goTab]; doc == nil || doc.line != 42 {
		t.Fatalf("expected target line 42 for %s, got doc=%+v", goURL, doc)
	}
	if len(external) != 0 {
		t.Fatalf("plain click on source file triggered OS open: %v", external)
	}

	// 2. Plain click on file:// markdown link opens a Mako tab (no OS open).
	p.Click(linkCenterOf(t, p, mdURL))
	p.Frame()
	mdTab := docTabID("", mdFile)
	if !slices.Contains(m.layout.peekTabs(), mdTab) {
		t.Fatalf("plain click on %s did not open tab %q (tabs=%v)", mdURL, mdTab, m.layout.peekTabs())
	}
	if len(external) != 0 {
		t.Fatalf("plain click on markdown file triggered OS open: %v", external)
	}

	// 3. Relative markdown links: #L7 sets target line, #section keeps path cleanly,
	//    %20 unescapes spaces, and %23 preserves literal '#'.
	p.Click(linkCenterOf(t, p, relURL))
	p.Frame()
	if doc := m.layout.docs[mdTab]; doc == nil || doc.line != 7 {
		t.Fatalf("expected target line 7 for %s, got doc=%+v", relURL, doc)
	}

	p.Click(linkCenterOf(t, p, relHeadingURL))
	p.Frame()
	if !slices.Contains(m.layout.peekTabs(), mdTab) {
		t.Fatalf("heading fragment link %s did not resolve to %q", relHeadingURL, mdTab)
	}

	p.Click(linkCenterOf(t, p, relSpacedURL))
	p.Frame()
	spacedTab := docTabID("", spacedFile)
	if !slices.Contains(m.layout.peekTabs(), spacedTab) {
		t.Fatalf("percent-escaped link %s did not open tab %q (tabs=%v)", relSpacedURL, spacedTab, m.layout.peekTabs())
	}
	if doc := m.layout.docs[spacedTab]; doc == nil || doc.line != 7 {
		t.Fatalf("expected target line 7 for %s, got doc=%+v", relSpacedURL, doc)
	}

	p.Click(linkCenterOf(t, p, relHashURL))
	p.Frame()
	hashTab := docTabID("", hashFile)
	if !slices.Contains(m.layout.peekTabs(), hashTab) {
		t.Fatalf("percent-escaped '#' link %s did not open tab %q (tabs=%v)", relHashURL, hashTab, m.layout.peekTabs())
	}

	// 4. Cmd/Ctrl+click on file:// links preserves OS open behavior instead of opening a tab.
	p.ClickWith(linkCenterOf(t, p, goURL), cmdMods)
	p.Frame()
	p.ClickWith(linkCenterOf(t, p, mdURL), cmdMods)
	p.Frame()
	if len(external) != 2 || external[0] != goFile || external[1] != mdFile {
		t.Fatalf("cmd+click external opens = %v, want [%q %q]", external, goFile, mdFile)
	}

	// 5. Web links still open externally on plain click.
	p.Click(linkCenterOf(t, p, webURL))
	p.Frame()
	if len(external) != 3 || external[2] != webURL {
		t.Fatalf("web link external opens = %v, want trailing %q", external, webURL)
	}

	// 6. Local directory file:// links open externally rather than an error editor tab.
	p.Click(linkCenterOf(t, p, dirURL))
	p.Frame()
	if len(external) != 4 || external[3] != subDir {
		t.Fatalf("dir link external opens = %v, want trailing %q", external, subDir)
	}
	if slices.Contains(m.layout.peekTabs(), docTabID("", subDir)) {
		t.Fatal("directory link opened an editor tab instead of OS open")
	}

	// 7. Unsupported file:// host authority is rejected on both plain and modified clicks.
	if runtime.GOOS != "windows" {
		tabsBefore := len(m.layout.peekTabs())
		extBefore := len(external)
		p.Click(linkCenterOf(t, p, badAuthURL))
		p.Frame()
		p.ClickWith(linkCenterOf(t, p, badAuthURL), cmdMods)
		p.Frame()
		if len(m.layout.peekTabs()) != tabsBefore || len(external) != extBefore {
			t.Fatalf("unsupported authority %s was opened: tabs=%v external=%v", badAuthURL, m.layout.peekTabs(), external)
		}
	}
}

func TestChatFileLinkLineJumpAndMarkdownPreviewSwitch(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	project := t.TempDir()
	goFile := filepath.Join(project, "main.go")
	mdFile := filepath.Join(project, "docs", "notes.md")
	if err := os.MkdirAll(filepath.Dir(mdFile), 0o755); err != nil {
		t.Fatal(err)
	}
	var goLines []string
	goLines = append(goLines, "package main")
	for i := 2; i <= 55; i++ {
		goLines = append(goLines, fmt.Sprintf("// line %d", i))
	}
	if err := os.WriteFile(goFile, []byte(strings.Join(goLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var mdLines []string
	mdLines = append(mdLines, "# Notes")
	for i := 2; i <= 15; i++ {
		mdLines = append(mdLines, fmt.Sprintf("Paragraph line %d", i))
	}
	if err := os.WriteFile(mdFile, []byte(strings.Join(mdLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}
	if err := savePrefs(prefs{DaemonMode: "auto", Language: "en"}.normalized()); err != nil {
		t.Fatal(err)
	}
	useTestDaemon(t, cfg)
	m := newModel(cfg, "")
	ctx, cancel := context.WithCancel(context.Background())
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1200, 800))
	p.Setup(func() {
		setup(m)
		m.post = p.Post
		m.applyDaemonMode()
	})
	t.Cleanup(func() {
		cancel()
		m.shutdown()
		p.Close()
	})
	pollTestDaemon(t, p, m, ctx)
	probeUntil(t, p, "the app's daemon", func() bool { return signal.Peek(m.sessions.Conn).OK })
	self := signal.Peek(m.sessions.Conn).Self.GetId()

	host := pageHost{
		m:   m,
		id:  "sess-1",
		doc: docInfo{Node: self, Path: joinPath(project, "conversation.md")},
	}

	// Jump to line 42 of multiline main.go via file:// URI and verify visible caret.
	host.Open(testFileURL(goFile) + "#L42-L50")
	goTab := docTabID(self, goFile)
	probeUntil(t, p, "main.go loaded at line 42", func() bool {
		d, ok := m.doc(goTab)
		doc := m.layout.docs[goTab]
		return ok && !d.Loading && doc != nil && doc.editor != nil && signal.Peek(doc.editor.Caret).Line == 42
	})

	// Open docs/notes.md, switch it into Markdown Preview mode, then jump to #L7.
	host.Open("docs/notes.md")
	mdTab := docTabID(self, mdFile)
	probeUntil(t, p, "notes.md loaded", func() bool {
		d, ok := m.doc(mdTab)
		return ok && !d.Loading && m.layout.docModel(mdTab) != nil && m.layout.docModel(mdTab).editor != nil
	})
	signal.Set(m.layout.docs[mdTab].preview, true)
	p.Frame()
	if !signal.Peek(m.layout.docs[mdTab].preview) {
		t.Fatal("expected notes.md to be in preview mode before line jump")
	}

	host.Open("docs/notes.md#L7")
	probeUntil(t, p, "notes.md switched to edit mode at line 7", func() bool {
		doc := m.layout.docs[mdTab]
		return doc != nil && !signal.Peek(doc.preview) && doc.editor != nil && signal.Peek(doc.editor.Caret).Line == 7
	})
}

func TestRemoteMarkdownHomeLinkEditSaveAndDirectoryBrowser(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", fakeHome)
	}
	homeNote := filepath.Join(fakeHome, "remote-notes.md")
	if err := os.WriteFile(homeNote, []byte("# Original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	remoteProject := filepath.Join(fakeHome, "repo")
	remoteDocsDir := filepath.Join(remoteProject, "docs")
	if err := os.MkdirAll(remoteDocsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	const remoteNode = "remote-peer"
	cfg := config.Default()
	cfg.NodeID = remoteNode
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}
	if err := savePrefs(prefs{DaemonMode: "auto", Language: "en"}.normalized()); err != nil {
		t.Fatal(err)
	}
	useTestDaemon(t, cfg)
	m := newModel(cfg, "")
	type browserCall struct{ node, path, sel string }
	var browsed []browserCall
	m.openBrowserHook = func(node, path, sel string) {
		browsed = append(browsed, browserCall{node: node, path: path, sel: sel})
	}

	ctx, cancel := context.WithCancel(context.Background())
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1200, 800))
	p.Setup(func() {
		setup(m)
		m.post = p.Post
		m.applyDaemonMode()
	})
	t.Cleanup(func() {
		cancel()
		m.shutdown()
		p.Close()
	})
	pollTestDaemon(t, p, m, ctx)
	probeUntil(t, p, "the app's daemon", func() bool { return signal.Peek(m.sessions.Conn).OK })

	// Present a different local machine ID so GUI treats remoteNode as a remote peer,
	// while the local test daemon still serves NodeId == remoteNode directly.
	conn := signal.Peek(m.sessions.Conn)
	conn.Self = &protocol.Node{Id: "local-gui", Name: "Local"}
	signal.Set(m.sessions.Conn, conn)
	if m.onThisMachine(remoteNode) {
		t.Fatal("expected remoteNode to be treated as remote")
	}

	host := pageHost{
		m:   m,
		id:  "sess-remote",
		doc: docInfo{Node: remoteNode, Path: joinPath(remoteProject, "conversation.md")},
	}

	// 1. Remote ~/remote-notes.md canonicalizes on the owning node so editing and saving succeeds.
	host.Open("~/remote-notes.md")
	canonicalTab := docTabID(remoteNode, homeNote)
	probeUntil(t, p, "remote home note loaded at canonical path", func() bool {
		d, ok := m.doc(canonicalTab)
		return ok && !d.Loading && d.Err == "" && d.Path == homeNote
	})
	if _, rawExists := m.doc(docTabID(remoteNode, "~/remote-notes.md")); rawExists {
		t.Fatal("remote ~/ link created a tab with unexpanded ~ path")
	}
	signal.Set(m.layout.docs[canonicalTab].text, "# Saved remotely\n")
	m.docEdited(canonicalTab, "# Saved remotely\n")
	m.saveDoc(canonicalTab, false)
	probeUntil(t, p, "remote home note saved", func() bool {
		d, ok := m.doc(canonicalTab)
		return ok && !d.Saving && !d.Dirty && d.SaveErr == ""
	})
	if got, err := os.ReadFile(homeNote); err != nil || string(got) != "# Saved remotely\n" {
		t.Fatalf("saved file = %q (err=%v), want %q", string(got), err, "# Saved remotely\n")
	}

	// 2. Remote directory (without trailing slash) routes to openBrowser instead of an error editor tab.
	host.Open("docs")
	probeUntil(t, p, "remote directory opened in browser", func() bool { return len(browsed) == 1 })
	if browsed[0].node != remoteNode || browsed[0].path != remoteDocsDir {
		t.Fatalf("openBrowser = %+v, want node=%q path=%q", browsed[0], remoteNode, remoteDocsDir)
	}
	if slices.Contains(m.layout.peekTabs(), docTabID(remoteNode, remoteDocsDir)) {
		t.Fatal("remote directory opened a failed editor tab")
	}

	// 3. Remote directory with trailing slash and Cmd/Ctrl+click (OpenExternal) also route to browser.
	host.OpenExternal(testFileURL(remoteDocsDir) + "/")
	probeUntil(t, p, "remote directory OpenExternal routed to browser", func() bool { return len(browsed) == 2 })
	if browsed[1].node != remoteNode || browsed[1].path != remoteDocsDir {
		t.Fatalf("openBrowser[1] = %+v, want node=%q path=%q", browsed[1], remoteNode, remoteDocsDir)
	}
}

func TestRemoteExitPlanModeAndContextlessMarkdownLinks(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	localFile := filepath.Join(t.TempDir(), "local-secret.txt")
	if err := os.WriteFile(localFile, []byte("local only\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	remoteProject := filepath.Join(t.TempDir(), "remote-repo")
	remoteTarget := filepath.Join(remoteProject, "main.go")
	if err := os.MkdirAll(remoteProject, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(remoteTarget, []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	const remoteNode = "remote-peer"
	cfg := config.Default()
	cfg.NodeID = remoteNode
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}
	if err := savePrefs(prefs{DaemonMode: "auto", Language: "en"}.normalized()); err != nil {
		t.Fatal(err)
	}
	useTestDaemon(t, cfg)
	m := newModel(cfg, "")
	var external []string
	m.openExternalURL = func(raw string) error {
		external = append(external, raw)
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	// Render both a remote ExitPlanMode approval card and context-less markdownText.
	const remoteSessionID = "sess-remote-plan"
	remoteLink := testFileURL(remoteTarget)
	planPayload, err := json.Marshal(map[string]any{
		"plan": "Review [remote-main](" + remoteLink + ") and [rel-main](main.go#L1)\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	planApproval := &protocol.Approval{
		Id:    "appr-plan",
		Tool:  "ExitPlanMode",
		Kind:  protocol.ToolExitPlan,
		Input: string(planPayload),
	}
	localLink := testFileURL(localFile)
	webLink := "https://example.com/guide"
	ctxLessMD := "No context: [local](" + localLink + ") [home](~/notes.md) [rel](main.go) [web](" + webLink + ")\n"

	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1200, 800))
	p.Setup(func() {
		setup(m)
		m.post = p.Post
		m.applyDaemonMode()
	})
	t.Cleanup(func() {
		cancel()
		m.shutdown()
		p.Close()
	})
	pollTestDaemon(t, p, m, ctx)
	probeUntil(t, p, "the app's daemon", func() bool { return signal.Peek(m.sessions.Conn).OK })

	conn := signal.Peek(m.sessions.Conn)
	conn.Self = &protocol.Node{Id: "local-gui", Name: "Local"}
	signal.Set(m.sessions.Conn, conn)
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
		Id:      remoteSessionID,
		NodeId:  remoteNode,
		Project: remoteProject,
	}})

	// 1. Remote ExitPlanMode plan card resolves links on the session's remote node, not local GUI.
	planProbe := ggui.NewProbe(planCard(m, remoteSessionID, planApproval), ggui.Sz(900, 400))
	defer planProbe.Close()
	planProbe.Frame()
	planProbe.Click(linkCenterOf(t, planProbe, remoteLink))
	remoteTab := docTabID(remoteNode, remoteTarget)
	probeUntil(t, p, "remote ExitPlanMode link opened on remote node", func() bool {
		d, ok := m.doc(remoteTab)
		return ok && !d.Loading && d.Node == remoteNode
	})
	if m.layout.hasTab(docTabID("", remoteTarget)) || m.layout.hasTab(docTabID("local-gui", remoteTarget)) {
		t.Fatalf("remote ExitPlanMode link opened on local node: tabs=%v", m.layout.peekTabs())
	}

	// 2. Remote ExitPlanMode chat tool fold also resolves relative links on the session's remote node.
	relTarget := filepath.Join(remoteProject, "other.go")
	if err := os.WriteFile(relTarget, []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	foldPayload, err := json.Marshal(map[string]any{"plan": "See [other](other.go)\n"})
	if err != nil {
		t.Fatal(err)
	}
	foldMsg := &protocol.ChatMessage{
		Role: "tool",
		Tool: "ExitPlanMode",
		Kind: protocol.ToolExitPlan,
		Text: string(foldPayload),
	}
	foldProbe := ggui.NewProbe(toolBodyFor(m, remoteSessionID, foldMsg), ggui.Sz(900, 400))
	defer foldProbe.Close()
	foldProbe.Frame()
	foldProbe.Click(linkCenterOf(t, foldProbe, "other.go"))
	relTab := docTabID(remoteNode, relTarget)
	probeUntil(t, p, "remote ExitPlanMode tool fold link opened on remote node", func() bool {
		d, ok := m.doc(relTab)
		return ok && !d.Loading && d.Node == remoteNode
	})

	// 3. Context-less markdownText refuses all file links while still opening web links.
	ctxProbe := ggui.NewProbe(markdownText(m, ctxLessMD), ggui.Sz(900, 200))
	defer ctxProbe.Close()
	ctxProbe.Frame()
	tabsBefore := len(m.layout.peekTabs())
	ctxProbe.Click(linkCenterOf(t, ctxProbe, localLink))
	ctxProbe.Click(linkCenterOf(t, ctxProbe, "~/notes.md"))
	ctxProbe.Click(linkCenterOf(t, ctxProbe, "main.go"))
	ctxProbe.Frame()
	if len(m.layout.peekTabs()) != tabsBefore || len(external) != 0 {
		t.Fatalf("context-less markdownText opened a file link: tabs=%v external=%v", m.layout.peekTabs(), external)
	}
	ctxProbe.Click(linkCenterOf(t, ctxProbe, webLink))
	ctxProbe.Frame()
	if len(external) != 1 || external[0] != webLink {
		t.Fatalf("context-less markdownText web link external=%v, want [%q]", external, webLink)
	}
}

// Tests that inject a session or peer identity need one real daemon snapshot.
// Continuous polling would replace their fixtures during subsequent frames.
func pollTestDaemon(t *testing.T, p *ggui.Probe, m *model, ctx context.Context) {
	t.Helper()
	probeUntil(t, p, "daemon link", m.link.isLinked)
	go m.poll(ctx)
}
