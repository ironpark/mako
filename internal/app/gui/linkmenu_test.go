package gui

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func menuItemLabels(p *ggui.Probe) []string {
	var out []string
	for _, n := range p.Semantics().Nodes(ggui.RoleMenuItem) {
		out = append(out, n.Name)
	}
	return out
}

func clickMenuItem(t *testing.T, p *ggui.Probe, label string) {
	t.Helper()
	n, ok := p.Semantics().Find(ggui.RoleMenuItem, label)
	if !ok {
		t.Fatalf("menu item %q not found (have %v)", label, menuItemLabels(p))
	}
	p.Click(ggui.Pt(n.Rect.Origin.X+n.Rect.Size.W/2, n.Rect.Origin.Y+n.Rect.Size.H/2))
	p.Frame()
}

func stubZedEditor(t *testing.T) (argsFile string) {
	t.Helper()
	dir := t.TempDir()
	argsFile = filepath.Join(dir, "zed-args.txt")
	var script string
	if runtime.GOOS == "windows" {
		script = filepath.Join(dir, "zed.bat")
		body := "@echo off\r\n> \"" + argsFile + "\" echo %*\r\n"
		if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	} else {
		script = filepath.Join(dir, "zed")
		body := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"" + argsFile + "\"\n"
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	zedList := []editor{{
		Name: "Zed", Programs: []string{"zed"}, At: atColon(),
		path: script,
	}}
	prev := found.Swap(&zedList)
	t.Cleanup(func() { found.Store(prev) })
	return argsFile
}

func waitFileContent(t *testing.T, path string) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(b))) > 0 {
			return strings.TrimSpace(string(b))
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s to be written", path)
	return ""
}

func TestLinkMenuFileAndDirectoryLinks(t *testing.T) {
	useEnglish(t)
	t.Setenv("MAKO_HOME", t.TempDir())

	project := t.TempDir()
	goFile := filepath.Join(project, "main.go")
	subDir := filepath.Join(project, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(goFile, []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	zedArgsFile := stubZedEditor(t)

	var mu sync.Mutex
	var revealed []string
	prevReveal := setRevealHook(func(path string) error {
		mu.Lock()
		revealed = append(revealed, path)
		mu.Unlock()
		return nil
	})
	t.Cleanup(func() { setRevealHook(prevReveal) })

	m := newModel(config.Default(), "")
	m.post = func(fn func()) { fn() }
	var external []string
	m.openExternalURL = func(raw string) error {
		external = append(external, raw)
		return nil
	}

	host := pageHost{
		m:  m,
		id: "sess-1",
		doc: docInfo{
			Node: "",
			Path: joinPath(project, "README.md"),
			Root: fileRoot{Node: "", Path: project},
		},
	}

	relLink := "main.go#L17"
	fileURLLink := testFileURL(goFile) + "#L17"
	dirLink := testFileURL(subDir) + "/"
	src := "Links: [main.go](" + relLink + ") [fileurl](" + fileURLLink + ") [sub](" + dirLink + ")\n"

	p := ggui.NewProbe(mdview.Page(host, src), ggui.Sz(900, 300))
	defer p.Close()
	p.Frame()

	// 1. Right-click relative link with line number (#L17).
	p.ClickButton(linkCenterOf(t, p, relLink), ggui.MouseButtonRight)
	p.Frame()
	labels := menuItemLabels(p)
	for _, want := range []string{"Open", fileManagerLabel(), "Open in Zed", "Open with default app", "Insert path in the message", "Copy path", "Copy relative path", "Copy link"} {
		if !slices.Contains(labels, want) {
			t.Fatalf("relative file link menu missing %q; got %v", want, labels)
		}
	}

	// Clicking "Open in Zed" launches the mocked Zed CLI with main.go:17.
	clickMenuItem(t, p, "Open in Zed")
	gotZed := waitFileContent(t, zedArgsFile)
	wantZed := goFile + ":17"
	if gotZed != wantZed {
		t.Fatalf("Zed args = %q, want %q", gotZed, wantZed)
	}

	// Re-open and verify Copy path, Copy relative path, Copy link, Reveal, and Open.
	p.ClickButton(linkCenterOf(t, p, relLink), ggui.MouseButtonRight)
	p.Frame()
	clickMenuItem(t, p, "Copy path")
	if got := p.Clipboard().Read(); got != goFile {
		t.Fatalf("Copy path clipboard = %q, want %q", got, goFile)
	}

	p.ClickButton(linkCenterOf(t, p, relLink), ggui.MouseButtonRight)
	p.Frame()
	clickMenuItem(t, p, "Copy relative path")
	if got := p.Clipboard().Read(); got != "main.go" {
		t.Fatalf("Copy relative path clipboard = %q, want %q", got, "main.go")
	}

	p.ClickButton(linkCenterOf(t, p, relLink), ggui.MouseButtonRight)
	p.Frame()
	clickMenuItem(t, p, "Copy link")
	if got := p.Clipboard().Read(); got != relLink {
		t.Fatalf("Copy link clipboard = %q, want %q", got, relLink)
	}

	p.ClickButton(linkCenterOf(t, p, relLink), ggui.MouseButtonRight)
	p.Frame()
	clickMenuItem(t, p, fileManagerLabel())
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(revealed)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	gotRevealed := slices.Clone(revealed)
	mu.Unlock()
	if len(gotRevealed) != 1 || gotRevealed[0] != goFile {
		t.Fatalf("revealed = %v, want [%q]", gotRevealed, goFile)
	}

	p.ClickButton(linkCenterOf(t, p, relLink), ggui.MouseButtonRight)
	p.Frame()
	clickMenuItem(t, p, "Open")
	tabID := docTabID("", goFile)
	if !slices.Contains(m.layout.peekTabs(), tabID) {
		t.Fatalf("Open menu item did not open tab %q (tabs=%v)", tabID, m.layout.peekTabs())
	}
	if doc := m.layout.docs[tabID]; doc == nil || doc.line != 17 {
		t.Fatalf("Open menu item line = %+v, want 17", doc)
	}

	// 2. Right-click file:// link: Copy link preserves the original file:// URL.
	p.ClickButton(linkCenterOf(t, p, fileURLLink), ggui.MouseButtonRight)
	p.Frame()
	clickMenuItem(t, p, "Copy link")
	if got := p.Clipboard().Read(); got != fileURLLink {
		t.Fatalf("file:// Copy link clipboard = %q, want %q", got, fileURLLink)
	}

	// 3. Right-click local directory link: omits "Open" and "Open in Zed", offers file manager + default app.
	p.ClickButton(linkCenterOf(t, p, dirLink), ggui.MouseButtonRight)
	p.Frame()
	dirLabels := menuItemLabels(p)
	if slices.Contains(dirLabels, "Open") || slices.Contains(dirLabels, "Open in Zed") {
		t.Fatalf("local directory link menu should omit Open and editors, got %v", dirLabels)
	}
	for _, want := range []string{fileManagerLabel(), "Open with default app", "Copy path"} {
		if !slices.Contains(dirLabels, want) {
			t.Fatalf("local directory link menu missing %q; got %v", want, dirLabels)
		}
	}
	clickMenuItem(t, p, "Open with default app")
	if len(external) != 1 || external[0] != subDir {
		t.Fatalf("external opens = %v, want [%q]", external, subDir)
	}
}

func TestLinkMenuWebAndMailtoLinks(t *testing.T) {
	useEnglish(t)
	t.Setenv("MAKO_HOME", t.TempDir())

	m := newModel(config.Default(), "")
	m.post = func(fn func()) { fn() }
	var external []string
	m.openExternalURL = func(raw string) error {
		external = append(external, raw)
		return nil
	}

	host := pageHost{m: m}
	webURL := "https://example.com/docs"
	mailtoURL := "mailto:hi@example.com?subject=Hello"

	if got := host.LinkMenu(""); got != nil {
		t.Fatalf("LinkMenu(\"\") = %v, want nil", got)
	}
	if got := host.LinkMenu("#heading"); got != nil {
		t.Fatalf("LinkMenu(\"#heading\") = %v, want nil", got)
	}

	p := ggui.NewProbe(mdview.Column(host, "Read [docs]("+webURL+") or email [hi]("+mailtoURL+").\n"), ggui.Sz(800, 200))
	defer p.Close()
	p.Frame()

	// Web link: Open in browser + Copy link.
	p.ClickButton(linkCenterOf(t, p, webURL), ggui.MouseButtonRight)
	p.Frame()
	if labels := menuItemLabels(p); !slices.Equal(labels, []string{"Open in browser", "Copy link"}) {
		t.Fatalf("web link menu = %v, want [Open in browser, Copy link]", labels)
	}
	clickMenuItem(t, p, "Open in browser")
	if len(external) != 1 || external[0] != webURL {
		t.Fatalf("external opens = %v, want [%q]", external, webURL)
	}

	p.ClickButton(linkCenterOf(t, p, webURL), ggui.MouseButtonRight)
	p.Frame()
	clickMenuItem(t, p, "Copy link")
	if got := p.Clipboard().Read(); got != webURL {
		t.Fatalf("web Copy link clipboard = %q, want %q", got, webURL)
	}

	// Mailto link: Open link + Copy email address + Copy link.
	p.ClickButton(linkCenterOf(t, p, mailtoURL), ggui.MouseButtonRight)
	p.Frame()
	if labels := menuItemLabels(p); !slices.Equal(labels, []string{"Open link", "Copy email address", "Copy link"}) {
		t.Fatalf("mailto link menu = %v, want [Open link, Copy email address, Copy link]", labels)
	}
	clickMenuItem(t, p, "Copy email address")
	if got := p.Clipboard().Read(); got != "hi@example.com" {
		t.Fatalf("Copy email address clipboard = %q, want %q", got, "hi@example.com")
	}

	p.ClickButton(linkCenterOf(t, p, mailtoURL), ggui.MouseButtonRight)
	p.Frame()
	clickMenuItem(t, p, "Copy link")
	if got := p.Clipboard().Read(); got != mailtoURL {
		t.Fatalf("mailto Copy link clipboard = %q, want %q", got, mailtoURL)
	}
}

func TestLinkMenuRemoteNodeLinks(t *testing.T) {
	useEnglish(t)
	t.Setenv("MAKO_HOME", t.TempDir())

	m := newModel(config.Default(), "")
	m.post = func(fn func()) { fn() }
	conn := signal.Peek(m.sessions.Conn)
	conn.Self = &protocol.Node{Id: "local-node", Name: "Local"}
	signal.Set(m.sessions.Conn, conn)
	signal.Set(m.sessions.Nodes, []*protocol.Node{
		{Id: "local-node", Name: "Local"},
		{Id: "remote-node", Name: "BuildBox"},
	})
	var browsed []string
	m.openBrowserHook = func(node, path, sel string) {
		browsed = append(browsed, node+"|"+path+"|"+sel)
	}

	host := pageHost{
		m:   m,
		id:  "sess-remote",
		doc: docInfo{Node: "remote-node", Path: "/srv/app/README.md", Root: fileRoot{Node: "remote-node", Path: "/srv/app"}},
	}

	p := ggui.NewProbe(mdview.Column(host, "See [pkg](pkg/) and [main.go](main.go).\n"), ggui.Sz(800, 200))
	defer p.Close()
	p.Frame()

	// Remote directory: Open folder + Show in BuildBox's files + Copy items.
	p.ClickButton(linkCenterOf(t, p, "pkg/"), ggui.MouseButtonRight)
	p.Frame()
	labels := menuItemLabels(p)
	if slices.Contains(labels, fileManagerLabel()) {
		t.Fatalf("remote dir menu must not offer local file manager: %v", labels)
	}
	for _, want := range []string{"Open folder", "Show in BuildBox's files", "Copy path", "Copy relative path"} {
		if !slices.Contains(labels, want) {
			t.Fatalf("remote dir menu missing %q; got %v", want, labels)
		}
	}
	clickMenuItem(t, p, "Show in BuildBox's files")
	if len(browsed) != 1 || browsed[0] != "remote-node|/srv/app/pkg|" {
		t.Fatalf("remote dir openBrowser = %v", browsed)
	}
}

func TestUserPromptURLExtractionAndContextMenu(t *testing.T) {
	useEnglish(t)
	t.Setenv("MAKO_HOME", t.TempDir())

	// 1. Plain text returns *widget.TextWidget directly (zero overhead).
	if w := userPromptText(pageHost{}, "Just plain prompt text with no links."); w == nil {
		t.Fatal("userPromptText returned nil")
	} else if _, ok := w.(*widget.TextWidget); !ok {
		t.Fatalf("plain userPromptText = %T, want *widget.TextWidget", w)
	}

	// 2. URL extraction cases.
	cases := []struct {
		name      string
		input     string
		wantLinks []string
	}{
		{
			name:      "plain text",
			input:     "hello world, nothing here",
			wantLinks: nil,
		},
		{
			name:      "trailing punctuation stripped",
			input:     "Visit https://example.com/docs.,;!? and http://example.org/a: thanks!",
			wantLinks: []string{"https://example.com/docs", "http://example.org/a"},
		},
		{
			name:      "balanced parentheses preserved",
			input:     "(see https://en.wikipedia.org/wiki/Go_(programming_language)).",
			wantLinks: []string{"https://en.wikipedia.org/wiki/Go_(programming_language)"},
		},
		{
			name:      "bracketed and angle URLs",
			input:     "[https://example.com/a(b)] and <https://example.com/c>",
			wantLinks: []string{"https://example.com/a(b)", "https://example.com/c"},
		},
		{
			name:      "file and mailto",
			input:     "Open file:///tmp/main.go#L9, or write mailto:hi@example.com.",
			wantLinks: []string{"file:///tmp/main.go#L9", "mailto:hi@example.com"},
		},
		{
			name:      "bare schemes and embedded words ignored",
			input:     "prefixhttps://example.com https:// mailto: mailto:bad",
			wantLinks: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			segs := extractPromptSegments(tc.input)
			if len(tc.wantLinks) == 0 {
				if len(segs) != 0 {
					t.Fatalf("extractPromptSegments(%q) = %+v, want nil", tc.input, segs)
				}
				return
			}
			var joined strings.Builder
			var links []string
			for _, s := range segs {
				joined.WriteString(s.text)
				if s.link {
					links = append(links, s.text)
				}
			}
			if joined.String() != tc.input {
				t.Fatalf("reconstructed %q != input %q", joined.String(), tc.input)
			}
			if !slices.Equal(links, tc.wantLinks) {
				t.Fatalf("links = %v, want %v", links, tc.wantLinks)
			}
		})
	}

	// 3. Probe right-click inside a rendered user chat bubble.
	m := newModel(config.Default(), "")
	m.post = func(fn func()) { fn() }
	var external []string
	m.openExternalURL = func(raw string) error {
		external = append(external, raw)
		return nil
	}
	project := t.TempDir()
	goFile := filepath.Join(project, "main.go")
	if err := os.WriteFile(goFile, []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	info := &protocol.SessionInfo{Id: "sess-u", Project: project}
	wiki := "https://en.wikipedia.org/wiki/Go_(programming_language)"
	fileURL := testFileURL(goFile) + "#L9"
	msg := &protocol.ChatMessage{
		Role: "user",
		Text: "Compare (" + wiki + ") with " + fileURL + ".",
	}

	p := ggui.NewProbe(chatTurn(m, "sess-u", info, msg, nil, nil), ggui.Sz(800, 200))
	defer p.Close()
	p.Frame()

	p.ClickButton(linkCenterOf(t, p, wiki), ggui.MouseButtonRight)
	p.Frame()
	if labels := menuItemLabels(p); !slices.Equal(labels, []string{"Open in browser", "Copy link"}) {
		t.Fatalf("user prompt wiki menu = %v", labels)
	}
	clickMenuItem(t, p, "Copy link")
	if got := p.Clipboard().Read(); got != wiki {
		t.Fatalf("user prompt Copy link = %q, want %q", got, wiki)
	}

	p.ClickButton(linkCenterOf(t, p, fileURL), ggui.MouseButtonRight)
	p.Frame()
	if labels := menuItemLabels(p); !slices.Contains(labels, "Open") || !slices.Contains(labels, "Copy link") {
		t.Fatalf("user prompt file:// menu = %v", labels)
	}
	clickMenuItem(t, p, "Open")
	if !slices.Contains(m.layout.peekTabs(), docTabID("", goFile)) {
		t.Fatalf("clicking Open in user prompt menu did not open %s", goFile)
	}
}

func FuzzExtractPromptSegments(f *testing.F) {
	f.Add("Check https://en.wikipedia.org/wiki/Go_(programming_language)).")
	f.Add("mailto:a@b.co, file:///tmp/a.go#L12; plain")
	f.Add("https:// http:// file:// mailto:")
	f.Fuzz(func(t *testing.T, s string) {
		segs := extractPromptSegments(s)
		if len(segs) == 0 {
			return
		}
		var b strings.Builder
		for _, seg := range segs {
			b.WriteString(seg.text)
			if seg.link && !isValidPromptURL(seg.text) {
				t.Fatalf("invalid link segment %q from %q", seg.text, s)
			}
		}
		if b.String() != s {
			t.Fatalf("reconstructed %q != original %q", b.String(), s)
		}
	})
}

func TestToolViewPathLineAndFetchURLContextMenus(t *testing.T) {
	useEnglish(t)
	t.Setenv("MAKO_HOME", t.TempDir())

	project := t.TempDir()
	goFile := filepath.Join(project, "app.go")
	if err := os.WriteFile(goFile, []byte("package main\n"), 0o600); err != nil {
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
		id:  "sess-t",
		doc: docInfo{Node: "", Path: joinPath(project, "plan.md"), Root: fileRoot{Node: "", Path: project}},
	}

	// 1. ToolRead pathLine: left-click opens file, right-click opens file menu.
	readRows := toolInputForHost(m, host, "Read", protocol.ToolRead, "", map[string]any{"path": "app.go"})
	pRead := ggui.NewProbe(widget.Column(readRows...).Stretch(), ggui.Sz(700, 120))
	defer pRead.Close()
	pRead.Frame()

	pathNode, ok := pRead.Semantics().Find(ggui.RoleMenu, "app.go")
	if !ok {
		t.Fatal("pathLine menu target app.go not found")
	}
	pathCenter := ggui.Pt(pathNode.Rect.Origin.X+pathNode.Rect.Size.W/2, pathNode.Rect.Origin.Y+pathNode.Rect.Size.H/2)

	pRead.ClickButton(pathCenter, ggui.MouseButtonRight)
	pRead.Frame()
	if labels := menuItemLabels(pRead); !slices.Contains(labels, "Open") || !slices.Contains(labels, "Copy path") {
		t.Fatalf("tool pathLine menu = %v", labels)
	}
	clickMenuItem(t, pRead, "Copy path")
	if got := pRead.Clipboard().Read(); got != goFile {
		t.Fatalf("tool pathLine Copy path = %q, want %q", got, goFile)
	}

	pRead.Click(pathCenter)
	pRead.Frame()
	if !slices.Contains(m.layout.peekTabs(), docTabID("", goFile)) {
		t.Fatalf("left-click on tool pathLine did not open %s", goFile)
	}

	// 2. ToolPatch rename row uses destination path for menu.
	movedFile := filepath.Join(project, "new.go")
	if err := os.WriteFile(movedFile, []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	patch := "*** Begin Patch\n*** Update File: old.go\n*** Move to: new.go\n@@\n-a\n+b\n*** End Patch\n"
	patchRows := toolInputForHost(m, host, "apply_patch", protocol.ToolPatch, "", map[string]any{"patch": patch})
	pPatch := ggui.NewProbe(widget.Column(patchRows...).Stretch(), ggui.Sz(700, 240))
	defer pPatch.Close()
	pPatch.Frame()
	movedNode, ok := pPatch.Semantics().Find(ggui.RoleMenu, "old.go → new.go")
	if !ok {
		t.Fatal("patch rename pathLine not found")
	}
	pPatch.ClickButton(ggui.Pt(movedNode.Rect.Origin.X+20, movedNode.Rect.Origin.Y+movedNode.Rect.Size.H/2), ggui.MouseButtonRight)
	pPatch.Frame()
	clickMenuItem(t, pPatch, "Copy path")
	if got := pPatch.Clipboard().Read(); got != movedFile {
		t.Fatalf("patch rename Copy path = %q, want %q", got, movedFile)
	}

	// 3. ToolFetch URL chip right-click menu.
	fetchURL := "https://example.com/api/v1"
	fetchRows := toolInputForHost(m, host, "WebFetch", protocol.ToolFetch, "", map[string]any{"url": fetchURL, "prompt": "summarize"})
	pFetch := ggui.NewProbe(widget.Column(fetchRows...).Stretch(), ggui.Sz(700, 160))
	defer pFetch.Close()
	pFetch.Frame()

	urlNode, ok := pFetch.Semantics().Find(ggui.RoleMenu, fetchURL)
	if !ok {
		t.Fatal("ToolFetch URL chip not found")
	}
	urlCenter := ggui.Pt(urlNode.Rect.Origin.X+urlNode.Rect.Size.W/2, urlNode.Rect.Origin.Y+urlNode.Rect.Size.H/2)
	pFetch.ClickButton(urlCenter, ggui.MouseButtonRight)
	pFetch.Frame()
	if labels := menuItemLabels(pFetch); !slices.Equal(labels, []string{"Open in browser", "Copy link"}) {
		t.Fatalf("ToolFetch URL menu = %v", labels)
	}
	clickMenuItem(t, pFetch, "Open in browser")
	if len(external) != 1 || external[0] != fetchURL {
		t.Fatalf("ToolFetch Open in browser external = %v, want [%q]", external, fetchURL)
	}
}

func TestChatImageContextMenu(t *testing.T) {
	useEnglish(t)
	t.Setenv("MAKO_HOME", t.TempDir())

	imgPath := filepath.Join(t.TempDir(), "shot.png")
	m := newModel(config.Default(), "")
	m.post = func(fn func()) { fn() }

	key := "\x00" + imgPath
	state := m.sessions.chatImages.add(key)
	m.sessions.chatImages.set(key, state, mdview.Image{Img: ggfx.NewImage(120, 80), Size: ggui.Sz(120, 80)})

	p := ggui.NewProbe(chatImage(m, "", imgPath, false), ggui.Sz(300, 200))
	defer p.Close()
	p.Frame()

	imgNode, ok := p.Semantics().Find(ggui.RoleImage, "shot.png")
	if !ok {
		t.Fatal("chatImage thumbnail not found in semantics")
	}
	center := ggui.Pt(imgNode.Rect.Origin.X+imgNode.Rect.Size.W/2, imgNode.Rect.Origin.Y+imgNode.Rect.Size.H/2)
	p.ClickButton(center, ggui.MouseButtonRight)
	p.Frame()
	labels := menuItemLabels(p)
	for _, want := range []string{"Open", fileManagerLabel(), "Open with default app", "Insert path in the message", "Copy path"} {
		if !slices.Contains(labels, want) {
			t.Fatalf("chatImage menu missing %q; got %v", want, labels)
		}
	}
	clickMenuItem(t, p, "Copy path")
	if got := p.Clipboard().Read(); got != imgPath {
		t.Fatalf("chatImage Copy path = %q, want %q", got, imgPath)
	}
}

func TestPluginPageLinkMenu(t *testing.T) {
	useEnglish(t)
	t.Setenv("MAKO_HOME", t.TempDir())

	var customOpened []string
	withCallback := pluginPage{
		onLink: func(dest string) { customOpened = append(customOpened, dest) },
	}
	if got := withCallback.LinkMenu(""); got != nil {
		t.Fatalf("pluginPage.LinkMenu(\"\") = %v, want nil", got)
	}
	if got := withCallback.LinkMenu("#anchor"); got != nil {
		t.Fatalf("pluginPage.LinkMenu(\"#anchor\") = %v, want nil", got)
	}

	// Render plugin Markdown with both custom and web links.
	customDest := "mako://plugin/detail/42"
	webDest := "https://example.com/plugin-docs"
	p := ggui.NewProbe(mdview.Column(withCallback, "Open [detail]("+customDest+") or [docs]("+webDest+").\n"), ggui.Sz(700, 200))
	defer p.Close()
	p.Frame()

	p.ClickButton(linkCenterOf(t, p, customDest), ggui.MouseButtonRight)
	p.Frame()
	if labels := menuItemLabels(p); !slices.Equal(labels, []string{"Open link", "Copy link"}) {
		t.Fatalf("plugin custom link menu = %v", labels)
	}
	clickMenuItem(t, p, "Open link")
	if len(customOpened) != 1 || customOpened[0] != customDest {
		t.Fatalf("plugin onLink calls = %v, want [%q]", customOpened, customDest)
	}

	p.ClickButton(linkCenterOf(t, p, webDest), ggui.MouseButtonRight)
	p.Frame()
	if labels := menuItemLabels(p); !slices.Equal(labels, []string{"Open in browser", "Copy link"}) {
		t.Fatalf("plugin web link menu = %v", labels)
	}
	clickMenuItem(t, p, "Copy link")
	if got := p.Clipboard().Read(); got != webDest {
		t.Fatalf("plugin Copy link = %q, want %q", got, webDest)
	}

	// Without onLink: web links still get Open in browser + Copy link, while file links are refused.
	noCallback := pluginPage{m: newModel(config.Default(), "")}
	if got := noCallback.LinkMenu("file:///etc/passwd"); got != nil {
		t.Fatalf("pluginPage without onLink unexpectedly returned file menu: %v", got)
	}
	if got := noCallback.LinkMenu("main.go"); got != nil {
		t.Fatalf("pluginPage without onLink unexpectedly returned relative file menu: %v", got)
	}
	if got := noCallback.LinkMenu("https://example.com"); len(got) != 2 {
		t.Fatalf("pluginPage without onLink web menu len = %d, want 2", len(got))
	}
}

func TestLinkMenuSchemeEnforcementPluginAndPageHost(t *testing.T) {
	useEnglish(t)
	t.Setenv("MAKO_HOME", t.TempDir())

	var hookMu sync.Mutex
	var hookOpened []string
	prevOpenHook := setOpenURLHook(func(raw string) error {
		hookMu.Lock()
		hookOpened = append(hookOpened, raw)
		hookMu.Unlock()
		return nil
	})
	t.Cleanup(func() { setOpenURLHook(prevOpenHook) })

	m := newModel(config.Default(), "")
	m.post = func(fn func()) { fn() }
	var external []string
	m.openExternalURL = func(raw string) error {
		external = append(external, raw)
		return nil
	}

	blockedSchemes := []string{
		`search-ms://query=x&crumb=location:\\evil\share`,
		"smb://evil/share",
		"SMB://evil/upper",
		"vscode://file/etc/passwd",
		"ms-msdt://id/PCWDiagnostic",
	}

	// 1. pluginPage via guiBlockHost{m: m}.MarkdownHost("", nil) (onLink == nil):
	//    non-HTTP(S) schemes (including mailto:) must NEVER open and right-click
	//    must offer ONLY "Copy link".
	pluginHost := guiBlockHost{m: m}.MarkdownHost("", nil)
	pluginExt, ok := pluginHost.(interface{ OpenExternal(string) })
	if !ok {
		t.Fatalf("MarkdownHost = %T, expected OpenExternal support", pluginHost)
	}
	pluginBlocked := append(slices.Clone(blockedSchemes), "mailto:hi@example.com", "MAILTO:hi@example.com")
	for _, dest := range pluginBlocked {
		pluginHost.Open(dest)
		pluginExt.OpenExternal(dest)
	}

	// Render blocked links in plugin Markdown and right-click each one.
	var pluginParts []string
	for i, dest := range pluginBlocked {
		pluginParts = append(pluginParts, "[p"+string(rune('a'+i))+"]("+dest+")")
	}
	pPlugin := ggui.NewProbe(mdview.Column(pluginHost, strings.Join(pluginParts, " ")+"\n"), ggui.Sz(900, 240))
	defer pPlugin.Close()
	pPlugin.Frame()

	for _, dest := range pluginBlocked {
		pPlugin.ClickButton(linkCenterOf(t, pPlugin, dest), ggui.MouseButtonRight)
		pPlugin.Frame()
		labels := menuItemLabels(pPlugin)
		if !slices.Equal(labels, []string{"Copy link"}) {
			t.Fatalf("pluginPage(onLink=nil) LinkMenu(%q) = %v, want [Copy link]", dest, labels)
		}
		clickMenuItem(t, pPlugin, "Copy link")
		if got := pPlugin.Clipboard().Read(); got != dest {
			t.Fatalf("pluginPage Copy link(%q) clipboard = %q", dest, got)
		}
	}

	// Case-insensitive HTTPS works on pluginPage and triggers openURLHook.
	upperHTTPS := "HTTPS://example.com/plugin-upper"
	pluginHost.Open(upperHTTPS)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		hookMu.Lock()
		n := len(hookOpened)
		hookMu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	hookMu.Lock()
	gotHook := slices.Clone(hookOpened)
	hookMu.Unlock()
	if !slices.Equal(gotHook, []string{upperHTTPS}) {
		t.Fatalf("pluginPage openURLHook calls = %v, want [%q]", gotHook, upperHTTPS)
	}
	if len(external) != 0 {
		t.Fatalf("pluginPage unexpectedly triggered model.openExternalURL: %v", external)
	}

	// 2. pageHost: unknown schemes neither open via Open/OpenExternal nor offer
	//    any Open menu item (only "Copy link"), while http(s) and mailto work.
	host := pageHost{m: m}
	for _, dest := range blockedSchemes {
		host.Open(dest)
		host.OpenExternal(dest)
	}
	if len(external) != 0 {
		t.Fatalf("pageHost opened blocked schemes: %v", external)
	}

	var hostParts []string
	for i, dest := range blockedSchemes {
		hostParts = append(hostParts, "[h"+string(rune('a'+i))+"]("+dest+")")
	}
	pHost := ggui.NewProbe(mdview.Column(host, strings.Join(hostParts, " ")+"\n"), ggui.Sz(900, 240))
	defer pHost.Close()
	pHost.Frame()

	for _, dest := range blockedSchemes {
		pHost.ClickButton(linkCenterOf(t, pHost, dest), ggui.MouseButtonRight)
		pHost.Frame()
		labels := menuItemLabels(pHost)
		if !slices.Equal(labels, []string{"Copy link"}) {
			t.Fatalf("pageHost LinkMenu(%q) = %v, want [Copy link]", dest, labels)
		}
		clickMenuItem(t, pHost, "Copy link")
		if got := pHost.Clipboard().Read(); got != dest {
			t.Fatalf("pageHost Copy link(%q) clipboard = %q", dest, got)
		}
	}

	// Allowed schemes on pageHost continue to open via Open and OpenExternal.
	allowed := []string{"https://example.com/ok", "HTTPS://example.com/upper", "mailto:hi@example.com"}
	for _, dest := range allowed {
		host.Open(dest)
		host.OpenExternal(dest)
	}
	wantExt := []string{
		"https://example.com/ok", "https://example.com/ok",
		"HTTPS://example.com/upper", "HTTPS://example.com/upper",
		"mailto:hi@example.com", "mailto:hi@example.com",
	}
	if !slices.Equal(external, wantExt) {
		t.Fatalf("pageHost allowed opens = %v, want %v", external, wantExt)
	}
}

func TestLinkMenuSyntacticDirDetectionWithoutStat(t *testing.T) {
	useEnglish(t)
	t.Setenv("MAKO_HOME", t.TempDir())

	project := t.TempDir()
	realDir := filepath.Join(project, "realdir")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stubZedEditor(t)

	m := newModel(config.Default(), "")
	m.post = func(fn func()) { fn() }
	host := pageHost{
		m:  m,
		id: "sess-nostat",
		doc: docInfo{
			Node: "",
			Path: joinPath(project, "README.md"),
			Root: fileRoot{Node: "", Path: project},
		},
	}

	missingDir := "does-not-exist-dir/"
	missingFileURLDir := testFileURL(filepath.Join(project, "missing-url-dir")) + "/"
	missingFile := "does-not-exist.go"
	realDirNoSlash := "realdir"
	realDirURLNoSlash := testFileURL(realDir)

	src := strings.Join([]string{
		"[mdir](" + missingDir + ")",
		"[murl](" + missingFileURLDir + ")",
		"[mfile](" + missingFile + ")",
		"[rdir](" + realDirNoSlash + ")",
		"[rurl](" + realDirURLNoSlash + ")",
	}, " ") + "\n"

	p := ggui.NewProbe(mdview.Page(host, src), ggui.Sz(900, 240))
	defer p.Close()
	p.Frame()

	// Non-existent paths with trailing '/' are treated syntactically as directories.
	for _, dirDest := range []string{missingDir, missingFileURLDir} {
		p.ClickButton(linkCenterOf(t, p, dirDest), ggui.MouseButtonRight)
		p.Frame()
		labels := menuItemLabels(p)
		if slices.Contains(labels, "Open") || slices.Contains(labels, "Open in Zed") {
			t.Fatalf("trailing-slash dir %q should omit Open and editors, got %v", dirDest, labels)
		}
		if !slices.Contains(labels, fileManagerLabel()) || !slices.Contains(labels, "Copy path") {
			t.Fatalf("trailing-slash dir %q missing dir items, got %v", dirDest, labels)
		}
		p.Click(ggui.Pt(5, 5))
		p.Frame()
	}

	// Non-existent file and actual local directory WITHOUT trailing '/' are both
	// treated syntactically as files (proving LinkMenu never calls os.Stat).
	for _, fileDest := range []string{missingFile, realDirNoSlash, realDirURLNoSlash} {
		p.ClickButton(linkCenterOf(t, p, fileDest), ggui.MouseButtonRight)
		p.Frame()
		labels := menuItemLabels(p)
		if !slices.Contains(labels, "Open") || !slices.Contains(labels, "Open in Zed") {
			t.Fatalf("no-trailing-slash path %q should be treated as file without os.Stat, got %v", fileDest, labels)
		}
		p.Click(ggui.Pt(5, 5))
		p.Frame()
	}
}

func TestToolViewLiteralPathsAndNilModelFetchChip(t *testing.T) {
	useEnglish(t)
	t.Setenv("MAKO_HOME", t.TempDir())

	project := t.TempDir()
	names := []string{"notes#1.md", "a?b.txt", "100%25.txt"}
	for _, name := range names {
		if runtime.GOOS == "windows" && strings.Contains(name, "?") {
			continue
		}
		if err := os.WriteFile(filepath.Join(project, name), []byte("literal\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	m := newModel(config.Default(), "")
	m.post = func(fn func()) { fn() }
	var external []string
	m.openExternalURL = func(raw string) error {
		external = append(external, raw)
		return nil
	}
	host := pageHost{
		m:  m,
		id: "sess-lit",
		doc: docInfo{
			Node: "",
			Path: joinPath(project, "plan.md"),
			Root: fileRoot{Node: "", Path: project},
		},
	}

	for _, name := range names {
		wantPath := filepath.Join(project, name)
		rows := toolInputForHost(m, host, "Read", protocol.ToolRead, "", map[string]any{"path": name})
		p := ggui.NewProbe(widget.Column(rows...).Stretch(), ggui.Sz(700, 120))
		p.Frame()

		node, ok := p.Semantics().Find(ggui.RoleMenu, name)
		if !ok {
			p.Close()
			t.Fatalf("literal pathLine %q not found", name)
		}
		center := ggui.Pt(node.Rect.Origin.X+node.Rect.Size.W/2, node.Rect.Origin.Y+node.Rect.Size.H/2)

		// Right-click -> Copy path preserves #, ?, %25 untouched, and omits redundant Copy link.
		p.ClickButton(center, ggui.MouseButtonRight)
		p.Frame()
		labels := menuItemLabels(p)
		if slices.Contains(labels, "Copy link") {
			p.Close()
			t.Fatalf("literal pathLine %q menu should omit redundant Copy link: %v", name, labels)
		}
		clickMenuItem(t, p, "Copy path")
		if got := p.Clipboard().Read(); got != wantPath {
			p.Close()
			t.Fatalf("literal pathLine %q Copy path = %q, want %q", name, got, wantPath)
		}

		// Left-click opens the exact literal path tab.
		p.Click(center)
		p.Frame()
		wantTab := docTabID("", wantPath)
		if !slices.Contains(m.layout.peekTabs(), wantTab) {
			p.Close()
			t.Fatalf("left-click on literal pathLine %q did not open tab %q (tabs=%v)", name, wantTab, m.layout.peekTabs())
		}

		// Cmd/Ctrl+click opens the exact literal path externally.
		before := len(external)
		p.ClickWith(center, testCmdMods())
		p.Frame()
		if len(external) != before+1 || external[before] != wantPath {
			p.Close()
			t.Fatalf("cmd+click on literal pathLine %q external = %v, want trailing %q", name, external, wantPath)
		}
		p.Close()
	}

	// fetchURLChip with host.m == nil renders plain text with no context menu.
	fetchURL := "https://example.com/nil-model"
	nilRows := toolInputForHost(nil, pageHost{}, "WebFetch", protocol.ToolFetch, "", map[string]any{"url": fetchURL, "prompt": "check"})
	pNil := ggui.NewProbe(widget.Column(nilRows...).Stretch(), ggui.Sz(700, 160))
	defer pNil.Close()
	pNil.Frame()

	if _, hasMenu := pNil.Semantics().Find(ggui.RoleMenu, fetchURL); hasMenu {
		t.Fatal("fetchURLChip with host.m == nil unexpectedly wrapped URL in a ContextMenu")
	}
	for _, n := range pNil.Semantics().Nodes(ggui.RoleMenu) {
		t.Fatalf("fetchURLChip with host.m == nil rendered RoleMenu node: %+v", n)
	}
	pNil.ClickButton(ggui.Pt(120, 12), ggui.MouseButtonRight)
	pNil.Frame()
	if labels := menuItemLabels(pNil); len(labels) != 0 {
		t.Fatalf("right-click on nil-model fetchURLChip opened menu: %v", labels)
	}
}
