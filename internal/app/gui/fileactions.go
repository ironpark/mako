package gui

import (
	"context"
	"maps"
	goruntime "runtime"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

var (
	moveToTrashMu   sync.RWMutex
	moveToTrashHook func(string) error

	openPathMu  sync.RWMutex
	openURLHook func(string) error
	revealHook  func(string) error
)

// setMoveToTrashHook replaces platform.MoveToTrash for tests so they never
// touch the user's real Trash. Pass nil to restore the platform implementation.
func setMoveToTrashHook(fn func(string) error) func(string) error {
	moveToTrashMu.Lock()
	prev := moveToTrashHook
	moveToTrashHook = fn
	moveToTrashMu.Unlock()
	return prev
}

func setOpenURLHook(fn func(string) error) func(string) error {
	openPathMu.Lock()
	prev := openURLHook
	openURLHook = fn
	openPathMu.Unlock()
	return prev
}

func setRevealHook(fn func(string) error) func(string) error {
	openPathMu.Lock()
	prev := revealHook
	revealHook = fn
	openPathMu.Unlock()
	return prev
}

func callOpenURL(target string) error {
	openPathMu.RLock()
	hook := openURLHook
	openPathMu.RUnlock()
	if hook != nil {
		return hook(target)
	}
	return platform.OpenURL(target)
}

func callReveal(path string) error {
	openPathMu.RLock()
	hook := revealHook
	openPathMu.RUnlock()
	if hook != nil {
		return hook(path)
	}
	return platform.Reveal(path)
}

// openURLAsync hands target to the desktop off the UI goroutine so D-Bus
// session dials and XDG Desktop Portal OpenURI round-trips never stall the
// window loop.
func openURLAsync(target string) {
	if target == "" {
		return
	}
	go func() { _ = callOpenURL(target) }()
}

// revealPathAsync reveals path in the desktop's file manager off the UI
// goroutine.
func revealPathAsync(path string) {
	if path == "" {
		return
	}
	go func() { _ = callReveal(path) }()
}

func trashFile(path string) error {
	moveToTrashMu.RLock()
	hook := moveToTrashHook
	moveToTrashMu.RUnlock()
	if hook != nil {
		return hook(path)
	}
	return platform.MoveToTrash(path)
}

// The Files tab's context menu: open a file, put its path in a message or
// on the clipboard, show it in the desktop's file manager when it is on
// this machine, start a session in a folder, and make, rename or delete
// files and folders on the node, each after asking.

// fileAsk is a file operation waiting on the user: a name for a new file
// or folder, or for a rename, or a yes to a delete or move to Trash.
type fileAsk struct {
	Op    string   // a protocol.File* operation
	Item  fileItem // the folder a new one goes in, or what is renamed or deleted
	Local bool     // item lives on this machine; delete moves it to the OS Trash
}

// parentDir is the folder a path on a node is in.
func parentDir(p string) string {
	sep := pathSep(p)
	i := strings.LastIndex(strings.TrimSuffix(p, sep), sep)
	if i <= 0 {
		return p[:i+1]
	}
	return p[:i]
}

// dirItem is the folder at path on a node, as a row of the tree.
func dirItem(node, path string) fileItem {
	return fileItem{Key: dirKey(node, path), Node: node, Path: path, Name: baseName(path), Dir: true}
}

// folderOf is the folder a new file goes in from an item: the item itself
// when it is one, else the folder it is in.
func folderOf(it fileItem) fileItem {
	if it.Dir {
		return it
	}
	return dirItem(it.Node, parentDir(it.Path))
}

// fileOps is a file operation waiting on the user in a window, the Files
// tab's or a node's file browser: the operation, the name typed for it,
// why it failed, and the dialogs asking.
type fileOps struct {
	Ask        *ggui.StateValue[fileAsk]
	Name, Err  *ggui.StateValue[string]
	NameOpen   *ggui.StateValue[bool]
	DeleteOpen *ggui.StateValue[bool]
}

func newFileOps() fileOps {
	return fileOps{Ask: ggui.State(fileAsk{}), Name: ggui.State(""), Err: ggui.State(""),
		NameOpen: ggui.State(false), DeleteOpen: ggui.State(false)}
}

// ask asks for what op needs: a name, or a yes.
func (o fileOps) ask(op string, it fileItem) {
	o.askFor(op, it, false)
}

// askFor asks for what op needs, noting whether it lives on this machine so
// delete prompts for Move to Trash instead of permanent remote deletion.
func (o fileOps) askFor(op string, it fileItem, local bool) {
	signal.Set(o.Ask, fileAsk{Op: op, Item: it, Local: local})
	signal.Set(o.Err, "")
	switch op {
	case protocol.FileDelete:
		signal.Set(o.DeleteOpen, true)
		return
	case protocol.FileRename:
		signal.Set(o.Name, it.Name)
	default:
		signal.Set(o.Name, "")
	}
	signal.Set(o.NameOpen, true)
}

// validName reports why a name cannot be a file's, or "" when it can.
func validName(name string) string {
	switch {
	case name == "":
		return T("Enter a name.")
	case name == "." || name == ".." || strings.ContainsAny(name, `/\`):
		return T("A name cannot be a path.")
	}
	return ""
}

// submit carries out the operation asked, on the node the item is on,
// reads its folder again, and hands done what it made. A failed delete,
// whose confirmation has closed, says why to note.
func (o fileOps) submit(m *model, note func(string), done func(fileAsk, *protocol.File)) {
	a := signal.Peek(o.Ask)
	it := a.Item
	req := &protocol.FileOp{NodeId: m.remoteID(it.Node), Op: a.Op, Path: it.Path}
	if a.Op != protocol.FileDelete {
		name := strings.TrimSpace(signal.Peek(o.Name))
		if why := validName(name); why != "" {
			signal.Set(o.Err, why)
			return
		}
		switch a.Op {
		case protocol.FileRename:
			if name == it.Name {
				signal.Set(o.NameOpen, false)
				return
			}
			req.To = joinPath(parentDir(it.Path), name)
		default:
			req.Path = joinPath(it.Path, name)
		}
	}
	finish := func(f *protocol.File, err error) {
		if err != nil {
			signal.Set(o.Err, nodeErr(err))
			if a.Op == protocol.FileDelete {
				note(nodeErr(err))
			}
			return
		}
		signal.Set(o.NameOpen, false)
		folder := it.Path
		if a.Op != protocol.FileCreate && a.Op != protocol.FileMkdir {
			folder = parentDir(it.Path)
		}
		m.loadDir(it.Node, folder, true)
		done(a, f)
	}
	if a.Op == protocol.FileDelete && m.onThisMachine(it.Node) {
		post := m.post
		if post == nil {
			return
		}
		path := it.Path
		go func() {
			err := trashFile(path)
			post(func() { finish(&protocol.File{Path: path}, err) })
		}()
		return
	}
	fetch(m, 15*time.Second, func(ctx context.Context, c *client.Client) (*protocol.File, error) {
		return c.FileOp(ctx, req)
	}, finish)
}

// dialogs are the name prompt and the delete confirmation, which submit.
func (o fileOps) dialogs(submit func()) ggui.Widget {
	return ggui.View(o.Ask, func(a fileAsk) ggui.Widget {
		title, action := T("New file"), T("Create")
		switch a.Op {
		case protocol.FileMkdir:
			title = T("New folder")
		case protocol.FileRename:
			title, action = T("Rename"), T("Rename")
		}
		delTitle := Tf("Delete %s?", a.Item.Name)
		delAction := T("Delete")
		what := T("This file is deleted from its node. It cannot be undone.")
		if a.Item.Dir {
			what = T("This folder and everything in it are deleted from its node. It cannot be undone.")
		}
		if a.Local {
			delTitle = Tf("Move %s to Trash?", a.Item.Name)
			delAction = T("Move to Trash")
			what = T("This file will be moved to the Trash. You can restore it from there.")
			if a.Item.Dir {
				what = T("This folder and everything in it will be moved to the Trash. You can restore it from there.")
			}
		}
		return widget.Stack(
			nameDialog(nameAsk{Open: o.NameOpen, Text: o.Name, Err: o.Err,
				Title: title, Field: T("File name"), Action: action, Submit: submit}),
			alertDialog(alertAsk{
				Open:        o.DeleteOpen,
				Title:       delTitle,
				Body:        what,
				Action:      delAction,
				Destructive: true,
				Confirm:     submit,
			}),
		)
	})
}

// askFile asks, in the Files tab, for what op needs.
func (m *model) askFile(op string, it fileItem) {
	m.files.Ops.askFor(op, it, m.onThisMachine(it.Node))
}

// submitFile carries out the operation the Files tab asked, then shows
// what it made: a new file in a tab, a new folder open.
func (m *model) submitFile() {
	m.files.Ops.submit(m, signal.Setter(m.files.Note), func(a fileAsk, f *protocol.File) {
		it := a.Item
		signal.Set(m.files.Note, "")
		switch a.Op {
		case protocol.FileCreate:
			m.openFile(fileItem{Key: dirKey(it.Node, f.GetPath()), Node: it.Node, Path: f.GetPath(), Name: baseName(f.GetPath())})
		case protocol.FileMkdir:
			signal.Update(m.files.Open, func(v map[string]bool) map[string]bool {
				v = maps.Clone(v)
				v[it.Key] = true
				return v
			})
		case protocol.FileRename, protocol.FileDelete:
			if p := signal.Peek(m.files.Preview); p.Key == it.Key {
				signal.Set(m.files.Preview, filePreview{})
			}
		}
	})
}

// toastEditorErr notifies the user when opening a path in an external editor fails.
func (m *model) toastEditorErr(msg string) {
	if m == nil || m.toaster == nil || msg == "" {
		return
	}
	m.toaster.Push(ui.Toast(T("Could not open editor"), msg).Destructive())
}

// relativePathForMenu returns path relative to rootPath when inside it,
// falling back to the Files panel's current root on the same node when
// rootPath is empty.
func (m *model) relativePathForMenu(node, path, rootPath string) string {
	if rootPath != "" {
		return subfolder(path, rootPath)
	}
	if m != nil {
		if root := signal.Untrack(m.filesRoot); root.Node == node && root.Path != "" {
			return subfolder(path, root.Path)
		}
	}
	return ""
}

// pathExternalMenuItems builds the OS-aware menu items for revealing or opening
// a file or folder externally: file manager, discovered editors (for files),
// and default desktop app on this machine, or the node's file browser remotely.
func (m *model) pathExternalMenuItems(node, path string, isDir bool, rootPath string, lineFn func() int, fail func(string)) []ui.MenuEntry {
	if m.onThisMachine(node) {
		it := fileItem{Node: node, Path: path, Name: baseName(path), Dir: isDir}
		items := []ui.MenuEntry{
			ui.MenuItem(fileManagerLabel(), func(ggui.UI) { m.showInFileManager(it) }),
		}
		if !isDir {
			items = append(items, m.editorItems(node, path, lineFn, fail)...)
		}
		items = append(items, ui.MenuItem(T("Open with default app"), func(ggui.UI) { m.openExternal(path) }))
		return items
	}
	sel := path
	dir := parentDir(path)
	if isDir {
		sel = ""
		dir = path
	}
	return []ui.MenuEntry{
		ui.MenuItem(Tf("Show in %s's files", nodeName(m.sessions.peekNodes(), node)), func(ggui.UI) {
			m.openBrowser(node, dir, sel)
		}),
	}
}

// pathCopyMenuItems builds the shared path insertion and clipboard menu items.
func (m *model) pathCopyMenuItems(node, path, rootPath string) []ui.MenuEntry {
	items := []ui.MenuEntry{
		ui.MenuItem(T("Insert path in the message"), func(ggui.UI) { m.insertPath("", path) }),
		ui.MenuItem(T("Copy path"), func(ggui.UI) { ggui.CurrentClipboard().Write(path) }),
	}
	if rel := m.relativePathForMenu(node, path, rootPath); rel != "" {
		items = append(items, ui.MenuItem(T("Copy relative path"), func(ggui.UI) { ggui.CurrentClipboard().Write(rel) }))
	}
	return items
}

// fileTreeVirtualHeight enables ui.TreeWidget's built-in VirtualList + Scroll
// while letting Layout clamp to the enclosing pane's finite MaxH.
const fileTreeVirtualHeight = 1e9

type fileRowHit struct {
	minY, maxY float64
	item       fileItem
}

// fileTreeHits records visible file-tree row bands during Paint so a single
// outer ui.ContextMenuAt can dispatch row vs. background menus without mounting
// a ContextMenuWidget/PopupWidget/MenuWidget per row.
type fileTreeHits struct {
	rowH     float64
	origin   ggui.Point
	treeRect ggui.Rect
	rows     []fileRowHit
}

func (h *fileTreeHits) wrapScope(child ggui.Widget) ggui.Widget {
	return ggui.FromFuncs(
		func(c ggui.Constraints, env ggui.Env) ggui.Size { return ggui.MeasureWidget(child, c, env) },
		func(dst *ggui.Canvas, r ggui.Rect) {
			if dst.TakesInput() {
				h.origin = r.Origin
				h.treeRect = ggui.Rect{}
				h.rows = h.rows[:0]
			}
			dst.Paint(child, r)
		},
	)
}

func (h *fileTreeHits) wrapTree(child ggui.Widget) ggui.Widget {
	return ggui.FromFuncs(
		func(c ggui.Constraints, env ggui.Env) ggui.Size { return ggui.MeasureWidget(child, c, env) },
		func(dst *ggui.Canvas, r ggui.Rect) {
			if dst.TakesInput() {
				h.treeRect = r
			}
			dst.Paint(child, r)
		},
	)
}

func (h *fileTreeHits) wrapRow(child ggui.Widget, it fileItem) ggui.Widget {
	return ggui.FromFuncs(
		func(c ggui.Constraints, env ggui.Env) ggui.Size { return ggui.MeasureWidget(child, c, env) },
		func(dst *ggui.Canvas, r ggui.Rect) {
			if dst.TakesInput() && !dst.Visible(r).Empty() {
				cy := r.Origin.Y + r.Size.H/2
				h.rows = append(h.rows, fileRowHit{
					minY: cy - h.rowH/2,
					maxY: cy + h.rowH/2,
					item: it,
				})
			}
			dst.Paint(child, r)
		},
	)
}

func (h *fileTreeHits) rowAt(localAt ggui.Point) (fileItem, bool) {
	pt := h.origin.Add(localAt)
	if !h.treeRect.Contains(pt) {
		return fileItem{}, false
	}
	for _, row := range h.rows {
		if pt.Y >= row.minY && pt.Y < row.maxY {
			return row.item, true
		}
	}
	return fileItem{}, false
}

// fileMenuItems builds the context menu entries for a row of the Files tab.
func fileMenuItems(m *model, it fileItem) []ui.MenuEntry {
	root := signal.Untrack(m.filesRoot)
	var items []ui.MenuEntry
	switch {
	case it.Dir:
		items = append(items,
			ui.MenuItem(T("New session here…"), func(ggui.UI) { m.openNew(it.Node, it.Path) }))
	case isImage(it.Name):
		items = append(items, ui.MenuItem(T("Preview"), func(turn ggui.UI) { turn.Set(m.files.Sel, it.Key); m.openPreview(it) }))
	default:
		items = append(items, ui.MenuItem(T("Open"), func(turn ggui.UI) { turn.Set(m.files.Sel, it.Key); m.openFile(it) }))
	}
	items = append(items, m.pathCopyMenuItems(it.Node, it.Path, root.Path)...)
	items = append(items, m.pathExternalMenuItems(it.Node, it.Path, it.Dir, root.Path, nil, signal.Setter(m.files.Note))...)
	if it.Dir {
		items = append(items, m.editorItems(it.Node, it.Path, nil, signal.Setter(m.files.Note))...)
	}
	items = append(items, ui.MenuSeparator())
	if it.Root {
		// A project's folder is the project's to keep: it is copied
		// from, and made in, but not cut, renamed or deleted here.
		items = append(items, ui.MenuItem(T("Copy"), func(turn ggui.UI) {
			turn.Set(m.files.Clip, pathDrag{Node: it.Node, Path: it.Path, Dir: true})
		}))
		items = append(items, folderItems(m, dirItem(it.Node, it.Path), m.askFile)...)
		return append(items, ui.MenuSeparator(), ui.MenuItem(T("Refresh"), func(turn ggui.UI) {
			m.reloadOpen(it.Node, it.Path, turn.Peek(m.files.Open))
		}))
	}
	items = append(items, clipItems(m, it)...)
	items = append(items, folderItems(m, folderOf(it), m.askFile)...)
	deleteLabel := T("Delete…")
	if m.onThisMachine(it.Node) {
		deleteLabel = T("Move to Trash…")
	}
	items = append(items,
		ui.MenuItem(T("Rename…"), func(ggui.UI) { m.askFile(protocol.FileRename, it) }),
		ui.MenuSeparator(),
		ui.MenuItem(deleteLabel, func(ggui.UI) { m.askFile(protocol.FileDelete, it) }),
	)
	return items
}

// fileManagerLabel names the desktop's file manager in its menu item.
func fileManagerLabel() string {
	switch goruntime.GOOS {
	case "darwin":
		return T("Show in Finder")
	case "windows":
		return T("Show in Explorer")
	}
	return T("Show in file manager")
}

// showInFileManager opens a folder in the desktop's file manager, or shows
// a file selected in the folder it is in, off the UI goroutine so D-Bus /
// XDG Desktop Portal calls never block rendering.
func (m *model) showInFileManager(it fileItem) {
	var post func(func())
	if m != nil && m.post != nil {
		post = m.post
	} else if h, ok := ggui.LookupHost(); ok && h != nil {
		post = h.Post
	}
	path, dir := it.Path, it.Dir
	go func() {
		var err error
		if dir {
			err = callOpenURL(path)
		} else {
			err = callReveal(path)
		}
		if err != nil && post != nil && m != nil {
			msg := err.Error()
			post(func() { signal.Set(m.files.Note, msg) })
		}
	}()
}

// newInRoot is the Files header's menu of what to make in the project.
func newInRoot(m *model, r fileRoot) ggui.Widget {
	root := dirItem(r.Node, r.Path)
	return iconMenu(ui.MenuWith(icon("plus"),
		ui.MenuItem(T("New file…"), func(ggui.UI) { m.askFile(protocol.FileCreate, root) }),
		ui.MenuItem(T("New folder…"), func(ggui.UI) { m.askFile(protocol.FileMkdir, root) }),
	).Name(T("New in project")), 6)
}

// fileDialogs are the Files tab's name prompt and delete confirmation.
func fileDialogs(m *model) ggui.Widget { return m.files.Ops.dialogs(m.submitFile) }
