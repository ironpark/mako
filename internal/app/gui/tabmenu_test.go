package gui

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// setEditorsForTest deterministically overrides the discovered external
// editors for the duration of t and restores the previous override on cleanup.
func setEditorsForTest(t testing.TB, list []editor) {
	t.Helper()
	cp := slices.Clone(list)
	prev := setEditorsOverride(&cp)
	t.Cleanup(func() { setEditorsOverride(prev) })
}

type editorCall struct {
	editor editor
	path   string
	line   int
}

func mockEditorsForTest(t testing.TB) ([]editor, func() []editorCall, *error) {
	t.Helper()
	zedKind := editorKindByName(t, "Zed")
	vscodeKind := editorKindByName(t, "VS Code")
	list := []editor{
		{editorKind: vscodeKind, path: "/mock/bin/code"},
		{editorKind: zedKind, path: "/mock/bin/zed"},
	}
	setEditorsForTest(t, list)

	var (
		mu    sync.Mutex
		calls []editorCall
	)
	var retErr error
	prev := setOpenEditorHook(func(e editor, path string, line int) error {
		mu.Lock()
		calls = append(calls, editorCall{editor: e, path: path, line: line})
		err := retErr
		mu.Unlock()
		return err
	})
	t.Cleanup(func() { setOpenEditorHook(prev) })

	return list, func() []editorCall {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}, &retErr
}

func editorKindByName(t testing.TB, name string) editorKind {
	t.Helper()
	for _, k := range editorKinds {
		if k.Name == name {
			return k
		}
	}
	t.Fatalf("editorKind %q not found", name)
	return editorKind{}
}

func TestEditorDiscoveryPathsAndLineArgs(t *testing.T) {
	zed := editorKindByName(t, "Zed")
	wantDarwin := []string{
		"/Applications/Zed.app/Contents/MacOS/cli",
		"~/Applications/Zed.app/Contents/MacOS/cli",
		"/Applications/Zed Preview.app/Contents/MacOS/cli",
		"~/Applications/Zed Preview.app/Contents/MacOS/cli",
	}
	if !slices.Equal(zed.Paths["darwin"], wantDarwin) {
		t.Fatalf("Zed darwin paths = %v, want %v", zed.Paths["darwin"], wantDarwin)
	}
	wantLinux := []string{
		"~/.local/bin/zed",
		"/usr/local/bin/zed",
		"/var/lib/flatpak/exports/bin/dev.zed.Zed",
		"~/.local/share/flatpak/exports/bin/dev.zed.Zed",
	}
	if !slices.Equal(zed.Paths["linux"], wantLinux) {
		t.Fatalf("Zed linux paths = %v, want %v", zed.Paths["linux"], wantLinux)
	}
	wantWin := []string{`$LOCALAPPDATA\Programs\Zed\bin\zed.exe`}
	if !slices.Equal(zed.Paths["windows"], wantWin) {
		t.Fatalf("Zed windows paths = %v, want %v", zed.Paths["windows"], wantWin)
	}

	subl := editorKindByName(t, "Sublime Text")
	wantSublWin := []string{`$ProgramFiles\Sublime Text\subl.exe`}
	if !slices.Equal(subl.Paths["windows"], wantSublWin) {
		t.Fatalf("Sublime Text windows paths = %v, want %v", subl.Paths["windows"], wantSublWin)
	}

	// Verify ~/ and $VAR expansion handles set and unset variables cleanly.
	t.Setenv("LOCALAPPDATA", `C:\Users\dev\AppData\Local`)
	t.Setenv("ProgramFiles", `C:\Program Files`)
	if got, ok := expandEditorPath(`$LOCALAPPDATA\Programs\Zed\bin\zed.exe`, "/home/dev"); !ok || got != `C:\Users\dev\AppData\Local\Programs\Zed\bin\zed.exe` {
		t.Fatalf("expandEditorPath(Zed win) = (%q, %v)", got, ok)
	}
	if got, ok := expandEditorPath(`$ProgramFiles\Sublime Text\subl.exe`, "/home/dev"); !ok || got != `C:\Program Files\Sublime Text\subl.exe` {
		t.Fatalf("expandEditorPath(Sublime win) = (%q, %v)", got, ok)
	}
	if got, ok := expandEditorPath("~/.local/bin/zed", "/home/dev"); !ok || got != filepath.Join("/home/dev", ".local/bin/zed") {
		t.Fatalf("expandEditorPath(Zed linux) = (%q, %v)", got, ok)
	}
	t.Setenv("ProgramFiles", "")
	if got, ok := expandEditorPath(`$ProgramFiles\Sublime Text\subl.exe`, "/home/dev"); ok || got != "" {
		t.Fatalf("unset env var expanded to (%q, %v), want empty/false", got, ok)
	}
	if got, ok := expandEditorPath("~/.local/bin/zed", ""); ok || got != "" {
		t.Fatalf("empty home expanded to (%q, %v), want empty/false", got, ok)
	}

	// Verify :line formatting for Zed and VS Code.
	vscode := editorKindByName(t, "VS Code")
	if got := zed.At("/work/app.go", 42); !slices.Equal(got, []string{"/work/app.go:42"}) {
		t.Fatalf("Zed.At line 42 = %v", got)
	}
	if got := zed.At("/work/app.go", 0); !slices.Equal(got, []string{"/work/app.go"}) {
		t.Fatalf("Zed.At line 0 = %v", got)
	}
	if got := vscode.At("/work/app.go", 17); !slices.Equal(got, []string{"-g", "/work/app.go:17"}) {
		t.Fatalf("VS Code.At line 17 = %v", got)
	}
}

func TestRelativePathForMenuFallback(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Name: "local", Revision: protocol.Revision}})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
		Id: "s1", NodeId: "local", Agent: "claude", Project: "/work/proj", State: protocol.StateRunning,
	}})
	signal.Set(m.layout.Selected, "s1")

	if got := m.relativePathForMenu("local", "/work/proj/src/a.go", "/work/proj"); got != "src/a.go" {
		t.Fatalf("explicit rootPath: got %q, want src/a.go", got)
	}
	if got := m.relativePathForMenu("local", "/work/proj/src/a.go", ""); got != "src/a.go" {
		t.Fatalf("fallback filesRoot: got %q, want src/a.go", got)
	}
	if got := m.relativePathForMenu("other", "/work/proj/src/a.go", ""); got != "" {
		t.Fatalf("different node fallback: got %q, want empty", got)
	}
	if got := m.relativePathForMenu("local", "/outside/a.go", "/work/proj"); got != "" {
		t.Fatalf("outside root: got %q, want empty", got)
	}
}

func TestTabMenuDocTabLocal(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	_, getEditorCalls, editorErr := mockEditorsForTest(t)

	var (
		hookMu   sync.Mutex
		revealed []string
		opened   []string
	)
	prevReveal := setRevealHook(func(path string) error {
		hookMu.Lock()
		revealed = append(revealed, path)
		hookMu.Unlock()
		return nil
	})
	prevOpen := setOpenURLHook(func(target string) error {
		hookMu.Lock()
		opened = append(opened, target)
		hookMu.Unlock()
		return nil
	})
	t.Cleanup(func() {
		setRevealHook(prevReveal)
		setOpenURLHook(prevOpen)
	})

	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Name: "local", Revision: protocol.Revision}})
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "local", Name: "local", Revision: protocol.Revision}})

	rootPath := "/work/proj"
	filePath := "/work/proj/docs/README.md"
	id := docTabID("local", filePath)
	signal.Set(m.layout.Docs, map[string]docInfo{
		id: {
			Node:    "local",
			Path:    filePath,
			Root:    fileRoot{Node: "local", Path: rootPath},
			Preview: true,
			Dirty:   false,
		},
	})
	doc := &document{
		text:    ggui.State("line1\nline2\nline3\nline4\n"),
		saved:   "line1\nline2\nline3\nline4\n",
		preview: ggui.State(false),
	}
	m.layout.docs[id] = doc
	m.showTab(id)
	ed := m.docEditor(id)
	ed.GoToLine(3)

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Stack(
			widget.Align(ggui.Reactive(func() ggui.Widget {
				d, ok := signal.Get(m.layout.Docs)[id]
				if !ok {
					return widget.EmptyBox()
				}
				return docTab(m, id, d, true, true)
			})).At(0, 0),
			m.toaster.Widget(),
		).Expand()
	}, ggui.Sz(800, 600))
	defer p.Close()
	m.post = p.Post

	var clip *platform.MemoryClipboard
	p.OnFrame(func() { clip, _ = ggui.CurrentClipboard().(*platform.MemoryClipboard) })
	p.Frame()

	openTabMenu := func() {
		t.Helper()
		tabNode, ok := p.Find("README.md")
		if !ok {
			t.Fatalf("README.md tab not found:\n%s", p.Semantics())
		}
		p.ClickButton(tabNode.Center(), ggui.MouseButtonRight)
		p.Frame()
	}

	// 1. Verify preview + clean + markdown menu items, including Save disabled.
	openTabMenu()
	sem := p.Semantics()
	for _, want := range []string{
		"Keep tab",
		"Save",
		"Show Markdown preview",
		"Find…",
		"Reload from disk",
		fileManagerLabel(),
		"Open in VS Code",
		"Open in Zed",
		"Open with default app",
		"Insert path in the message",
		"Copy path",
		"Copy relative path",
		"Close",
	} {
		if _, ok := sem.Find(ggui.RoleMenuItem, want); !ok {
			t.Fatalf("docTab menu missing %q:\n%s", want, sem)
		}
	}
	saveItem, _ := sem.Find(ggui.RoleMenuItem, "Save")
	if !saveItem.Disabled {
		t.Fatal("Save should be disabled when document is clean")
	}

	// Click "Keep tab" -> clears Preview.
	clickMenuItem(t, p, "Keep tab")
	if d, _ := m.doc(id); d.Preview {
		t.Fatal("Keep tab did not clear Preview")
	}

	// 2. Mark dirty -> Save becomes enabled; Keep tab disappears.
	m.updateDoc(id, func(d *docInfo) { d.Dirty = true })
	p.Frame()
	openTabMenu()
	sem = p.Semantics()
	if _, ok := sem.Find(ggui.RoleMenuItem, "Keep tab"); ok {
		t.Fatal("Keep tab still shown after tab was kept")
	}
	saveItem, ok := sem.Find(ggui.RoleMenuItem, "Save")
	if !ok || saveItem.Disabled {
		t.Fatalf("Save should be enabled when Dirty=true, ok=%v disabled=%v", ok, saveItem.Disabled)
	}

	// Click "Show Markdown preview" -> toggles doc.preview to true.
	clickMenuItem(t, p, "Show Markdown preview")
	if !signal.Peek(doc.preview) {
		t.Fatal("Show Markdown preview did not toggle preview on")
	}

	// Reopen menu -> label now says "Edit Markdown source".
	openTabMenu()
	sem = p.Semantics()
	if _, ok := sem.Find(ggui.RoleMenuItem, "Edit Markdown source"); !ok {
		t.Fatalf("expected Edit Markdown source after toggling preview:\n%s", sem)
	}

	// Click "Open in Zed" -> passes caret line 3 without spawning process.
	clickMenuItem(t, p, "Open in Zed")
	calls := getEditorCalls()
	if len(calls) != 1 || calls[0].editor.Name != "Zed" || calls[0].path != filePath || calls[0].line != 3 {
		t.Fatalf("Open in Zed calls = %+v, want Zed %q line 3", calls, filePath)
	}

	// Click "Open in VS Code" with an error -> pushes destructive toast.
	*editorErr = errors.New("code cli failed")
	openTabMenu()
	clickMenuItem(t, p, "Open in VS Code")
	*editorErr = nil
	calls = getEditorCalls()
	if len(calls) != 2 || calls[1].editor.Name != "VS Code" || calls[1].path != filePath || calls[1].line != 3 {
		t.Fatalf("Open in VS Code calls = %+v, want VS Code %q line 3", calls, filePath)
	}
	if !strings.Contains(p.Semantics().String(), "Could not open editor") {
		t.Fatalf("expected destructive editor error toast:\n%s", p.Semantics())
	}

	// Click fileManagerLabel() -> triggers reveal hook asynchronously.
	openTabMenu()
	clickMenuItem(t, p, fileManagerLabel())
	if !p.WaitFor(func() bool {
		hookMu.Lock()
		defer hookMu.Unlock()
		return slices.Equal(revealed, []string{filePath})
	}, 2*time.Second) {
		t.Fatalf("reveal hook did not receive %q", filePath)
	}

	// Click "Open with default app" -> triggers openURL hook asynchronously.
	openTabMenu()
	clickMenuItem(t, p, "Open with default app")
	if !p.WaitFor(func() bool {
		hookMu.Lock()
		defer hookMu.Unlock()
		return slices.Equal(opened, []string{filePath})
	}, 2*time.Second) {
		t.Fatalf("openURL hook did not receive %q", filePath)
	}

	// Click "Copy path" and "Copy relative path".
	openTabMenu()
	clickMenuItem(t, p, "Copy path")
	if clip == nil || clip.Read() != filePath {
		t.Fatalf("Copy path clipboard = %q, want %q", clip.Read(), filePath)
	}

	openTabMenu()
	clickMenuItem(t, p, "Copy relative path")
	if clip == nil || clip.Read() != "docs/README.md" {
		t.Fatalf("Copy relative path clipboard = %q, want docs/README.md", clip.Read())
	}

	// Click "Find…" -> opens find.
	openTabMenu()
	clickMenuItem(t, p, "Find…")
	if !signal.Peek(m.overlays.FindOpen) {
		t.Fatal("Find… did not set FindOpen")
	}

	// Clear Dirty and click "Close" -> closes tab cleanly.
	m.updateDoc(id, func(d *docInfo) { d.Dirty = false })
	p.Frame()
	openTabMenu()
	clickMenuItem(t, p, "Close")
	if _, ok := m.doc(id); ok {
		t.Fatal("Close did not close the document tab")
	}
}

func TestTabMenuDocTabRemote(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	mockEditorsForTest(t)

	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Name: "local", Revision: protocol.Revision}})
	signal.Set(m.sessions.Nodes, []*protocol.Node{
		{Id: "local", Name: "local", Revision: protocol.Revision},
		{Id: "remote-1", Name: "buildbox", Revision: protocol.Revision},
	})

	filePath := "/srv/repo/cmd/main.go"
	id := docTabID("remote-1", filePath)
	signal.Set(m.layout.Docs, map[string]docInfo{
		id: {
			Node: "remote-1",
			Path: filePath,
			Root: fileRoot{Node: "remote-1", Path: "/srv/repo"},
		},
	})
	m.layout.docs[id] = &document{text: ggui.State("package main\n"), saved: "package main\n", preview: ggui.State(false)}
	m.showTab(id)

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Align(ggui.Reactive(func() ggui.Widget {
			d := signal.Get(m.layout.Docs)[id]
			return docTab(m, id, d, true, true)
		})).At(0, 0)
	}, ggui.Sz(800, 600))
	defer p.Close()
	p.Frame()

	tabNode, ok := p.Find("main.go")
	if !ok {
		t.Fatalf("main.go tab not found:\n%s", p.Semantics())
	}
	p.ClickButton(tabNode.Center(), ggui.MouseButtonRight)
	p.Frame()

	sem := p.Semantics()
	if _, ok := sem.Find(ggui.RoleMenuItem, "Show in buildbox's files"); !ok {
		t.Fatalf("remote docTab menu missing remote browser item:\n%s", sem)
	}
	for _, forbidden := range []string{
		fileManagerLabel(),
		"Open in Zed",
		"Open in VS Code",
		"Open with default app",
	} {
		if _, ok := sem.Find(ggui.RoleMenuItem, forbidden); ok {
			t.Fatalf("remote docTab menu unexpectedly showed local item %q:\n%s", forbidden, sem)
		}
	}
}

func TestTabMenuDiffTab(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	_, getEditorCalls, _ := mockEditorsForTest(t)

	var (
		hookMu   sync.Mutex
		revealed []string
	)
	prevReveal := setRevealHook(func(path string) error {
		hookMu.Lock()
		revealed = append(revealed, path)
		hookMu.Unlock()
		return nil
	})
	t.Cleanup(func() { setRevealHook(prevReveal) })

	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Name: "local", Revision: protocol.Revision}})
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "local", Name: "local", Revision: protocol.Revision}})

	repo := "/work/repo"
	rel := "pkg/foo.go"
	fullPath := joinPath(repo, rel)
	dt := diffTab{
		Root:    fileRoot{Node: "local", Path: repo},
		Repo:    repo,
		Preview: true,
		File:    &protocol.GitFile{Path: rel, Status: protocol.GitModified},
		Diff: &protocol.Diff{
			Lines: []*protocol.DiffLine{
				{Op: " ", Old: 10, New: 10, Text: "func a() {}"},
				{Op: "+", Old: 0, New: 11, Text: "func b() {}"},
			},
		},
	}
	id := diffTabID("local", repo, dt.against(), rel)
	signal.Set(m.layout.Diffs, map[string]diffTab{id: dt})
	m.showTab(id)

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Align(ggui.Reactive(func() ggui.Widget {
			d, ok := signal.Get(m.layout.Diffs)[id]
			if !ok {
				return widget.EmptyBox()
			}
			return diffTabFace(m, id, d, true, true)
		})).At(0, 0)
	}, ggui.Sz(800, 600))
	defer p.Close()
	m.post = p.Post

	var clip *platform.MemoryClipboard
	p.OnFrame(func() { clip, _ = ggui.CurrentClipboard().(*platform.MemoryClipboard) })
	p.Frame()

	openDiffMenu := func() {
		t.Helper()
		tabNode, ok := p.Find("foo.go")
		if !ok {
			t.Fatalf("foo.go diff tab not found:\n%s", p.Semantics())
		}
		p.ClickButton(tabNode.Center(), ggui.MouseButtonRight)
		p.Frame()
	}

	openDiffMenu()
	sem := p.Semantics()
	for _, want := range []string{
		"Keep tab",
		"Open file",
		fileManagerLabel(),
		"Open in Zed",
		"Open in VS Code",
		"Open with default app",
		"Insert path in the message",
		"Copy path",
		"Copy relative path",
		"Close",
	} {
		if _, ok := sem.Find(ggui.RoleMenuItem, want); !ok {
			t.Fatalf("diffTabFace menu missing %q:\n%s", want, sem)
		}
	}

	// Click "Open in Zed" -> passes firstChange(d.Diff) == 11.
	clickMenuItem(t, p, "Open in Zed")
	calls := getEditorCalls()
	if len(calls) != 1 || calls[0].editor.Name != "Zed" || calls[0].path != fullPath || calls[0].line != 11 {
		t.Fatalf("diff Open in Zed calls = %+v, want Zed %q line 11", calls, fullPath)
	}

	// Click reveal -> calls reveal hook with fullPath.
	openDiffMenu()
	clickMenuItem(t, p, fileManagerLabel())
	if !p.WaitFor(func() bool {
		hookMu.Lock()
		defer hookMu.Unlock()
		return slices.Equal(revealed, []string{fullPath})
	}, 2*time.Second) {
		t.Fatalf("diff reveal hook did not receive %q", fullPath)
	}

	// Copy path & Copy relative path.
	openDiffMenu()
	clickMenuItem(t, p, "Copy path")
	if clip == nil || clip.Read() != fullPath {
		t.Fatalf("diff Copy path = %q, want %q", clip.Read(), fullPath)
	}

	openDiffMenu()
	clickMenuItem(t, p, "Copy relative path")
	if clip == nil || clip.Read() != rel {
		t.Fatalf("diff Copy relative path = %q, want %q", clip.Read(), rel)
	}

	// Deleted diff hides "Open file".
	m.updateDiff(id, func(d *diffTab) {
		d.File = &protocol.GitFile{Path: rel, Status: protocol.GitDeleted}
	})
	p.Frame()
	openDiffMenu()
	if _, ok := p.Semantics().Find(ggui.RoleMenuItem, "Open file"); ok {
		t.Fatal("deleted diff tab should not offer Open file")
	}

	// Click "Close" -> removes diff tab.
	clickMenuItem(t, p, "Close")
	if _, ok := signal.Peek(m.layout.Diffs)[id]; ok {
		t.Fatal("Close did not remove diff tab")
	}
}

func TestTabMenuDocHeaderParity(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	_, getEditorCalls, _ := mockEditorsForTest(t)

	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Name: "local", Revision: protocol.Revision}})
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "local", Name: "local", Revision: protocol.Revision}})

	rootPath := "/work/proj"
	filePath := "/work/proj/notes/guide.md"
	id := docTabID("local", filePath)
	signal.Set(m.layout.Docs, map[string]docInfo{
		id: {
			Node:  "local",
			Path:  filePath,
			Root:  fileRoot{Node: "local", Path: rootPath},
			Dirty: true,
		},
	})
	m.layout.docs[id] = &document{text: ggui.State("a\nb\nc\n"), saved: "a\n", preview: ggui.State(false)}
	m.docEditor(id).GoToLine(2)

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Align(ggui.Reactive(func() ggui.Widget {
			return docHeader(m, id, signal.Get(m.layout.Docs)[id])
		})).At(0, 0)
	}, ggui.Sz(800, 600))
	defer p.Close()
	p.Frame()

	btn, ok := p.Find("File actions")
	if !ok {
		t.Fatalf("File actions button not found:\n%s", p.Semantics())
	}
	p.Click(btn.Center())
	p.Frame()

	sem := p.Semantics()
	for _, want := range []string{
		"Save",
		"Show Markdown preview",
		"Find…",
		"Reload from disk",
		fileManagerLabel(),
		"Open in VS Code",
		"Open in Zed",
		"Open with default app",
		"Insert path in the message",
		"Copy path",
		"Copy relative path",
		"Close file",
	} {
		if _, ok := sem.Find(ggui.RoleMenuItem, want); !ok {
			t.Fatalf("docHeader File actions menu missing %q:\n%s", want, sem)
		}
	}
	if _, ok := sem.Find(ggui.RoleMenuItem, "Keep tab"); ok {
		t.Fatal("docHeader File actions menu should not include Keep tab")
	}

	clickMenuItem(t, p, "Open in Zed")
	calls := getEditorCalls()
	if len(calls) != 1 || calls[0].editor.Name != "Zed" || calls[0].path != filePath || calls[0].line != 2 {
		t.Fatalf("docHeader Open in Zed calls = %+v, want Zed %q line 2", calls, filePath)
	}
}

func TestTabMenuSecondaryWindowTabBar(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	mockEditorsForTest(t)

	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Name: "local", Revision: protocol.Revision}})
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "local", Name: "local", Revision: protocol.Revision}})

	docPath := "/work/proj/app.go"
	docID := docTabID("local", docPath)
	signal.Set(m.layout.Docs, map[string]docInfo{
		docID: {Node: "local", Path: docPath, Root: fileRoot{Node: "local", Path: "/work/proj"}, Preview: true, Dirty: true},
	})
	m.layout.docs[docID] = &document{text: ggui.State("package main\n"), saved: "", preview: ggui.State(false)}

	dt := diffTab{
		Root:    fileRoot{Node: "local", Path: "/work/proj"},
		Repo:    "/work/proj",
		Preview: true,
		File:    &protocol.GitFile{Path: "diff.go", Status: protocol.GitModified},
	}
	diffID := diffTabID("local", "/work/proj", dt.against(), "diff.go")
	signal.Set(m.layout.Diffs, map[string]diffTab{diffID: dt})

	m.showTab(docID)
	m.showTab(diffID)
	group := paneGroupForKey(m, m.ws.layoutKey, 1)

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true,
			widget.Align(keyedPaneTabBar(m, m.ws.layoutKey, 1, group, true, func() {}, nil, nil)).At(0, 0))
	}, ggui.Sz(800, 600))
	defer p.Close()
	p.Frame()

	// Right-click doc tab in secondary tab bar.
	docNode, ok := p.Find("app.go")
	if !ok {
		t.Fatalf("app.go tab not found in keyedPaneTabBar:\n%s", p.Semantics())
	}
	p.ClickButton(docNode.Center(), ggui.MouseButtonRight)
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleMenuItem, "Open in Zed"); !ok {
		t.Fatalf("keyedPaneTabBar doc tab menu missing Open in Zed:\n%s", p.Semantics())
	}
	if _, ok := p.Semantics().Find(ggui.RoleMenuItem, "Keep tab"); !ok {
		t.Fatalf("keyedPaneTabBar doc tab menu missing Keep tab:\n%s", p.Semantics())
	}
	p.Type(ggui.Mods{}, ggui.KeyEscape)
	p.Frame()

	// Double-click doc tab in secondary tab bar -> keeps preview tab.
	p.Click(docNode.Center())
	p.Frame()
	p.Click(docNode.Center())
	p.Frame()
	if d, _ := m.doc(docID); d.Preview {
		t.Fatal("double-click in keyedPaneTabBar did not keep preview doc tab")
	}

	// Right-click diff tab in secondary tab bar.
	diffNode, ok := p.Find("diff.go")
	if !ok {
		t.Fatalf("diff.go tab not found in keyedPaneTabBar:\n%s", p.Semantics())
	}
	p.ClickButton(diffNode.Center(), ggui.MouseButtonRight)
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleMenuItem, "Open file"); !ok {
		t.Fatalf("keyedPaneTabBar diff tab menu missing Open file:\n%s", p.Semantics())
	}
	p.Type(ggui.Mods{}, ggui.KeyEscape)
	p.Frame()

	// Double-click diff tab in secondary tab bar -> keeps preview diff tab.
	p.Click(diffNode.Center())
	p.Frame()
	p.Click(diffNode.Center())
	p.Frame()
	if d := signal.Peek(m.layout.Diffs)[diffID]; d.Preview {
		t.Fatal("double-click in keyedPaneTabBar did not keep preview diff tab")
	}
}
