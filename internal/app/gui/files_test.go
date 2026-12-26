package gui

import (
	"bytes"
	"fmt"
	"image"
	pngenc "image/png"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The Files tab lists the session's project through its daemon, reads a
// folder as it opens, opens a text file chosen in a tab and previews an
// image.
func TestFilesTabBrowsesTheProject(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	project := t.TempDir()
	if err := os.MkdirAll(filepath.Join(project, "src"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"README.md": "# hello", "src/main.go": "package main\n"} {
		if err := os.WriteFile(filepath.Join(project, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	logo := image.NewRGBA(image.Rect(0, 0, 3, 2))
	var png bytes.Buffer
	if err := pngenc.Encode(&png, logo); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "logo.png"), png.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}
	// Use a chat-capable agent backed by the default shell so switching to Chat
	// mode below exercises the composer on every platform.
	cfg.Agents = map[string]agentspec.Agent{"claude": {Command: []string{agentspec.DefaultShell()}}}
	if err := savePrefs(prefs{DaemonMode: "auto"}.normalized()); err != nil {
		t.Fatal(err)
	}
	useTestDaemon(t, cfg)
	m := newModel(cfg, "")
	ctx := t.Context()
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1200, 800))
	p.Setup(func() {
		setup(m)
		m.start(ctx, p.Post)
	})
	defer p.Close()
	defer m.shutdown()

	probeUntil(t, p, "the window to reach the app's daemon", func() bool { return signal.Peek(m.sessions.Conn).OK })
	m.launch("claude", "", project)
	probeUntil(t, p, "the session", func() bool { return m.layout.peekActiveTab() != "" })
	session := m.layout.peekActiveTab()

	found := func(label string) func() bool {
		return func() bool { _, ok := p.Find(label); return ok }
	}
	probeUntil(t, p, "the project's files", found("README.md"))
	// A row's right click opens the row's menu, not the folder's that the
	// empty part of the list has.
	readme, _ := p.FindRole(ggui.RoleTreeItem, "README.md")
	p.ClickButton(readme.Center(), ggui.MouseButtonRight)
	p.Frame()
	if _, ok := p.Find(T("Rename…")); !ok {
		t.Fatal("a file's right click opened the folder's menu, not the file's")
	}
	p.Type(ggui.Mods{}, ggui.KeyEscape)
	p.Frame()
	src, _ := p.Find("src")
	p.Click(src.Center())
	probeUntil(t, p, "src to open", found("main.go"))
	f, _ := p.Find("main.go")
	p.Click(f.Center())
	// A text file opens in a tab, whole, to edit and save.
	path := filepath.Join(project, "src", "main.go")
	id := docTabID(signal.Peek(m.sessions.Conn).Self.GetId(), path)
	probeUntil(t, p, "the file's tab", func() bool { d, ok := m.doc(id); return ok && !d.Loading })
	if m.layout.peekActiveTab() != id || signal.Peek(m.layout.docs[id].text) != "package main\n" {
		t.Fatalf("tab %q shows %q", m.layout.peekActiveTab(), signal.Peek(m.layout.docs[id].text))
	}
	p.Frame()
	if _, ok := p.Find(T("Message")); ok {
		t.Fatal("a file view showed the chat composer")
	}
	p.Text("x")
	p.Frame()
	if d, _ := m.doc(id); !d.Dirty || signal.Peek(m.layout.docs[id].text) != "xpackage main\n" {
		t.Fatalf("after typing: dirty %v, %q", d.Dirty, signal.Peek(m.layout.docs[id].text))
	}
	m.saveSelected()
	probeUntil(t, p, "the save", func() bool { d, _ := m.doc(id); return !d.Saving && !d.Dirty })
	if got, _ := os.ReadFile(path); string(got) != "xpackage main\n" {
		t.Fatalf("saved %q", got)
	}
	// The Files tab still shows the project the file is in.
	if _, ok := p.Find("README.md"); !ok {
		t.Fatal("the Files tab left the project for the file's tab")
	}

	// The message box belongs to Chat, not Terminal or a file's tab.
	m.showTab(session)
	m.setChatMode(session, true)
	p.Frame()
	m.insertPath("", path)
	if got := m.composerDraft(session); got != filepath.Join("src", "main.go")+" " {
		t.Fatalf("composer %q, want the path from the project", got)
	}

	// Dragged onto the message box, a file goes with the message, not in
	// its text.
	m.setComposerDraft(session, "")
	f, _ = p.FindRole(ggui.RoleTreeItem, "main.go")
	box, ok := p.Find(T("Message"))
	if !ok {
		t.Fatal("no message box")
	}
	p.Press(f.Center())
	p.Move(f.Center().Add(ggui.Pt(-12, 6)))
	p.Move(box.Center())
	p.Move(box.Center())
	p.Release(box.Center())
	p.Frame()
	if got := signal.Peek(m.chatState(session).attached); len(got) != 1 || filepath.Base(got[0]) != "main.go" || m.composerDraft(session) != "" {
		t.Fatalf("attached %q, draft %q after the drag, want the file attached", got, m.composerDraft(session))
	}

	// An image is shown, and enlarged.
	logoRow, _ := p.FindRole(ggui.RoleTreeItem, "logo.png")
	p.Click(logoRow.Center())
	probeUntil(t, p, "the image", func() bool { return signal.Peek(m.files.Preview).Img != nil })
	if b := signal.Peek(m.files.Preview).Img.Bounds(); b.Dx() != 3 || b.Dy() != 2 {
		t.Fatalf("image of %v, want 3×2", b)
	}
	p.Tap(T("Enlarge"))
	if signal.Peek(m.files.Viewer) == nil {
		t.Fatal("the image did not open enlarged")
	}
	signal.Set(m.files.Viewer, nil)

	// A folder dropped from the desktop where nothing takes it opens a new
	// session in it.
	p.OnDrop(m.dropFolder)
	p.DropPaths(ggui.Pt(120, 500), filepath.Join(project, "src"))
	p.Frame()
	if l := m.launchShown(); l == nil || signal.Peek(l.Form).Project != filepath.Join(project, "src") {
		t.Fatalf("new session's tab shown: %v", l)
	}
}

// The listings of folders nothing shows are let go of; those of the
// project shown, of folders open, and of a node browsed are kept.
func TestPruneDirsKeepsWhatShows(t *testing.T) {
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "n", Project: "/p"}})
	m.sessions.dialing["s"] = true // no daemon to attach through
	m.showTab("s")
	signal.Set(m.files.Open, map[string]bool{dirKey("n", "/open"): true})
	m.files.browsing["b"] = 1
	dirs := map[string]dirListing{}
	for _, key := range []string{dirKey("n", "/p"), dirKey("n", "/p/sub"), dirKey("n", "/pq"), dirKey("n", "/q"), dirKey("n", "/open"), dirKey("b", "/anywhere")} {
		dirs[key] = dirListing{}
	}
	dirs[dirKey("n", "/reading")] = dirListing{Loading: true}
	signal.Set(m.files.Dirs, dirs)
	m.pruneDirs()
	got := slices.Sorted(maps.Keys(signal.Peek(m.files.Dirs)))
	want := slices.Sorted(slices.Values([]string{dirKey("n", "/p"), dirKey("n", "/p/sub"), dirKey("n", "/open"), dirKey("b", "/anywhere"), dirKey("n", "/reading")}))
	if !slices.Equal(got, want) {
		t.Fatalf("kept %q, want %q", got, want)
	}
}

func TestShellPathsQuote(t *testing.T) {
	got := shellPaths([]string{"/tmp/a.txt", "/Users/me/My Files", "it's", "/한글/파일"})
	want := `/tmp/a.txt '/Users/me/My Files' 'it'\''s' /한글/파일 `
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestFilesTreeVirtualizesAndSharesSingleContextMenu(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)
	m := newModel(config.Default(), "")
	const rootPath = "/proj"
	entries := make([]*protocol.DirEntry, 200)
	for i := range entries {
		entries[i] = &protocol.DirEntry{Name: fmt.Sprintf("file-%03d.go", i)}
	}
	signal.Set(m.files.Dirs, map[string]dirListing{
		dirKey("local", rootPath): {Entries: entries},
	})
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return filesView(m, panelRoots{Roots: []panelRoot{{fileRoot: fileRoot{Node: "local", Path: rootPath}}}}, false)
	}, ggui.Sz(320, 260))
	defer p.Close()
	p.Frame()

	sem := p.Semantics()
	treeItems, menus := 0, 0
	for _, n := range sem.All() {
		switch n.Role {
		case ggui.RoleTreeItem:
			treeItems++
		case ggui.RoleMenu:
			menus++
		}
	}
	if treeItems == 0 || treeItems >= 40 {
		t.Fatalf("virtualized file tree mounted %d RoleTreeItem nodes out of 200, want 1..39", treeItems)
	}
	if menus != 1 {
		t.Fatalf("file tree mounted %d RoleMenu nodes, want 1 shared ContextMenuAt", menus)
	}

	first, ok := p.FindRole(ggui.RoleTreeItem, "file-000.go")
	if !ok {
		t.Fatal("expected first visible file row file-000.go")
	}
	p.ClickButton(first.Center(), ggui.MouseButtonRight)
	p.Frame()
	if _, ok := p.Find(T("Rename…")); !ok {
		t.Fatal("right-clicking a file row did not open the row's context menu")
	}
}
