package gui

import (
	"context"
	"image/color"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A node other than this machine has no file manager here, so mako gives
// it one: a window of its own browsing the node's folders, as Finder or
// Explorer would this machine's. A file opens in a tab of the main window;
// files dropped on the window go up to the node, and a download comes
// down to this machine. It reads folders through the Files tab's cache, so
// the two show the same.

// browser is one window onto a node's files.
type browser struct {
	m    *model
	node string

	*navigator
	Open *ggui.StateValue[map[string]bool] // folders open in the list, by key
	Sel  *ggui.StateValue[string]          // the row chosen, by key

	Home  *ggui.StateValue[string]      // the node's home folder, once it is known
	Sort  *ggui.StateValue[browserSort] // how the list is sorted
	Query *ggui.StateValue[string]      // the filter the list's names are narrowed by

	Status   *ggui.StateValue[browserNote]
	Busy     *ggui.StateValue[string] // a copy under way, as it stands
	DropOver *ggui.StateValue[bool]
	cancel   context.CancelFunc // the copy under way

	Ops fileOps // the name prompt and the delete confirmation

	taps taps // a second tap on a row opens it
}

// browserNote is what the status bar says of the last copy or operation:
// a failure, or where a download went, with that to show in Finder.
type browserNote struct{ Text, Reveal string }

// openBrowser opens a window onto the folder path of node, with the file
// sel chosen when it is not "". A path that starts with ~ is the node's
// home.
func (m *model) openBrowser(node, path, sel string) {
	if m.openBrowserHook != nil {
		m.openBrowserHook(node, path, sel)
		return
	}
	if m.window == nil {
		return // a probe has no windows to open
	}
	if err := m.canTransfer(node); err != nil {
		m.toaster.Push(ui.Toast(T("Could not browse the node"), nodeErr(err)).Destructive())
		return
	}
	if !isAbsPath(path) {
		m.resolveBrowserPath(node, path, m.resolveHome, func(p string) { m.openBrowser(node, p, sel) })
		return
	}
	b := newBrowser(m, node, path)
	if sel != "" {
		signal.Set(b.Sel, dirKey(node, sel))
	}
	// closed runs once, as the window closes or fails to open, whichever
	// comes, and an open that fails after building may bring both.
	m.files.browsing[node]++
	var gone bool
	closed := func() {
		if gone {
			return
		}
		gone = true
		m.files.browsing[node]--
		if m.files.browsing[node] <= 0 {
			delete(m.files.browsing, node)
		}
		m.pruneDirs()
	}
	w, err := m.window.App().OpenWindow(ggui.Config{
		Title: b.title(path), Width: 860, Height: 560, MinWidth: 520, MinHeight: 320, Resizable: true,
	}, func() ggui.Widget {
		// Built under the window's own owner, which its closing disposes.
		w := ggui.CurrentWindow()
		signal.Watch(b.Path, func(p string) { w.SetTitle(b.title(p)) })
		signal.OnCleanup(b.stop)
		signal.OnCleanup(closed)
		return skin.ScrollControls(browserWindow(b))
	})
	if err != nil {
		closed()
		m.toaster.Push(ui.Toast(T("Could not browse the node"), err.Error()).Destructive())
		return
	}
	// Files dropped where no folder row takes them go into the folder
	// shown.
	w.OnDrop(b.dropHere)
}

// resolveBrowserPath expands a non-absolute path once via resolve and invokes
// open only when the resolved path is absolute; otherwise it pushes an error
// toast instead of recursing.
func (m *model) resolveBrowserPath(node, path string, resolve func(node, path string, done, fail func(string)), open func(string)) {
	if isAbsPath(path) {
		open(path)
		return
	}
	resolve(node, homeRelativePath(path), func(p string) {
		if !isAbsPath(p) {
			m.toaster.Push(ui.Toast(T("Could not browse the node"), T("The node did not return an absolute folder path.")).Destructive())
			return
		}
		open(p)
	}, func(why string) {
		m.toaster.Push(ui.Toast(T("Could not browse the node"), why).Destructive())
	})
}

// homeRelativePath converts an empty, "~", or relative path into a "~"-rooted
// path that resolveHome can resolve on a remote node.
func homeRelativePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || p == "." || p == "./" || p == `.\` || p == "~" || p == "~/" || p == `~\` {
		return "~"
	}
	if strings.HasPrefix(p, "~/") {
		return p
	}
	if strings.HasPrefix(p, `~\`) || strings.HasPrefix(p, `.\`) {
		return "~/" + strings.ReplaceAll(p[2:], `\`, "/")
	}
	return "~/" + strings.TrimPrefix(p, "./")
}

// resolveHome hands done path on node with its ~ written out, as the node
// reads it, or fail why it could not.
func (m *model) resolveHome(node, path string, done, fail func(string)) {
	req := &protocol.ListDir{NodeId: m.remoteID(node), Path: path}
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.Dir, error) {
		return c.ListDir(ctx, req)
	}, func(d *protocol.Dir, err error) {
		if err != nil {
			fail(nodeErr(err))
			return
		}
		if !isAbsPath(d.GetPath()) {
			fail(T("The node did not return an absolute folder path."))
			return
		}
		done(d.GetPath())
	})
}

func newBrowser(m *model, node, path string) *browser {
	b := &browser{
		m: m, node: node,
		Open:     ggui.State(map[string]bool{}),
		Sel:      ggui.State(""),
		Home:     ggui.State(""),
		Sort:     ggui.State(browserSort{}),
		Query:    ggui.State(""),
		Status:   ggui.State(browserNote{}),
		Busy:     ggui.State(""),
		DropOver: ggui.State(false),
		Ops:      newFileOps(),
	}
	b.navigator = newNavigator(path, func(p string) {
		signal.Set(b.Sel, "")
		signal.Set(b.Query, "") // a filter is the folder's it was typed in
		m.loadDir(node, p, true)
	})
	m.loadDir(node, path, true)
	m.resolveHome(node, "~", signal.Setter(b.Home), func(string) {})
	return b
}

// title is the window's title at path: the folder, and the node.
func (b *browser) title(path string) string {
	return baseName(path) + " — " + nodeName(b.m.sessions.peekNodes(), b.node)
}

func (b *browser) goHome() {
	if home := signal.Peek(b.Home); home != "" {
		b.goTo(home)
		return
	}
	b.m.resolveHome(b.node, "~", b.goTo, func(why string) { b.say(why, "") })
}

// children are the rows under a folder of the list, sorted as it is.
func (b *browser) children(it fileItem) []fileItem {
	return signal.Get(b.Sort).sorted(b.m.children(it))
}

// refresh reads the folder shown again, and every folder open in it.
func (b *browser) refresh() {
	b.m.reloadOpen(b.node, signal.Peek(b.Path), signal.Peek(b.Open))
}

// activate opens a row: a folder in the window, a file in a tab of the
// main window, which comes to the front.
func (b *browser) activate(it fileItem) {
	if it.Dir {
		b.goTo(it.Path)
		return
	}
	b.m.openItem(it, 0)
	b.m.window.Focus()
}

// tap chooses a row, and opens it when it was the row tapped just before.
func (b *browser) tap(it fileItem) {
	if it.Stub {
		return
	}
	if b.taps.again(it.Key) {
		b.activate(it)
	}
}

// taps tells a second tap on a row from a first: the row tapped last, and
// when.
type taps struct {
	key string
	at  time.Time
}

// again records a tap on the row key, and reports whether it was the
// second of a double tap.
func (t *taps) again(key string) bool {
	now := time.Now()
	if t.key == key && now.Sub(t.at) < doubleTap {
		t.key = ""
		return true
	}
	t.key, t.at = key, now
	return false
}

// say shows a note in the status bar, with a download to show by it.
func (b *browser) say(text, reveal string) { signal.Set(b.Status, browserNote{text, reveal}) }

// run copies files on a goroutine, showing how far it has got, then hands
// done what it made of it. One copy runs at a time.
func (b *browser) run(verb string, t *transfer, work func(context.Context, *client.Client) error, done func(error)) {
	if b.cancel != nil {
		b.say(T("Wait for the copy under way, or cancel it."), "")
		return
	}
	if err := b.m.canTransfer(b.node); err != nil {
		b.say(nodeErr(err), "")
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	b.say("", "")
	signal.Set(b.Busy, verb+"…")
	// Stopping the ticker does not close its channel, so the copy's end
	// is told to the goroutine showing its progress by finished.
	tick := time.NewTicker(250 * time.Millisecond)
	finished := make(chan struct{})
	go func() {
		defer tick.Stop()
		for {
			select {
			case <-finished:
				return
			case <-tick.C:
			}
			text := verb + " · " + byteSize(t.done.Load())
			if total := t.total.Load(); total > 0 {
				text += " / " + byteSize(total)
			}
			b.m.post(func() {
				if b.cancel != nil {
					signal.Set(b.Busy, text)
				}
			})
		}
	}()
	go func() {
		c, err := b.m.link.client(ctx)
		if err == nil {
			err = work(ctx, c)
		}
		close(finished)
		b.m.post(func() {
			cancel()
			b.cancel = nil
			signal.Set(b.Busy, "")
			if ctx.Err() != nil && err != nil {
				b.say(T("Cancelled."), "")
				return
			}
			done(err)
		})
	}()
}

// stop cancels the copy under way.
func (b *browser) stop() {
	if b.cancel != nil {
		b.cancel()
	}
}

// dropHere uploads files dropped where no folder row takes them into the
// folder shown.
func (b *browser) dropHere(ev ggui.DropEvent) {
	signal.Set(b.DropOver, false)
	b.upload(signal.Peek(b.Path), ev.Paths())
}

// upload copies the files at paths on this machine into the folder dir on
// the node.
func (b *browser) upload(dir string, paths []string) {
	if len(paths) == 0 {
		return
	}
	t := &transfer{}
	node := b.m.remoteID(b.node)
	b.run(Tf("Uploading %s", filesLabel(paths)), t, func(ctx context.Context, c *client.Client) error {
		t.total.Store(localSize(paths)) // off the window's goroutine: a folder may be large
		return upload(ctx, c, node, dir, paths, t)
	}, func(err error) {
		b.m.loadDir(b.node, dir, true)
		if err != nil {
			b.say(nodeErr(err), "")
			return
		}
		b.say(Tf("Uploaded %s.", filesLabel(paths)), "")
	})
}

// downloadsDir is where a download goes unless asked: the user's Downloads
// folder, else the home folder.
func downloadsDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return os.TempDir()
	}
	d := filepath.Join(home, "Downloads")
	if info, err := os.Stat(d); err == nil && info.IsDir() {
		return d
	}
	return home
}

// download copies a file or folder of the node into the folder dir here.
func (b *browser) download(it fileItem, dir string) {
	t := &transfer{}
	if !it.Dir {
		t.total.Store(it.Size)
	}
	node := b.m.remoteID(b.node)
	var to string
	b.run(Tf("Downloading %s", it.Name), t, func(ctx context.Context, c *client.Client) (err error) {
		to, err = download(ctx, c, node, it.Path, it.Dir, dir, t)
		return err
	}, func(err error) {
		if err != nil {
			b.say(nodeErr(err), "")
			return
		}
		b.say(Tf("Downloaded to %s.", prettyPath(to)), to)
	})
}

// downloadTo asks where a download goes, then makes it.
func (b *browser) downloadTo(it fileItem) {
	dialogs := ggui.CurrentHost().Dialogs()
	signal.Async(func() (string, error) {
		return dialogs.PickFolder(platform.FileDialog{Title: Tf("Download %s to", it.Name), Directory: downloadsDir()})
	}, func(dir string, err error) {
		if err == nil && dir != "" {
			b.download(it, dir)
		}
	})
}

// uploadFrom asks for files on this machine, then sends them into dir.
func (b *browser) uploadFrom(dir string) {
	dialogs := ggui.CurrentHost().Dialogs()
	signal.Async(func() ([]string, error) {
		return dialogs.OpenFiles(platform.FileDialog{Title: Tf("Upload to %s", baseName(dir))})
	}, func(paths []string, err error) {
		if err == nil {
			b.upload(dir, paths)
		}
	})
}

// askFile asks for what op on it needs: a name, or a yes.
func (b *browser) askFile(op string, it fileItem) { b.Ops.ask(op, it) }

// submitFile carries out the operation asked, and chooses what it made.
func (b *browser) submitFile() {
	b.Ops.submit(b.m, func(why string) { b.say(why, "") }, func(a fileAsk, f *protocol.File) {
		if a.Op != protocol.FileDelete {
			signal.Set(b.Sel, dirKey(a.Item.Node, f.GetPath()))
		}
	})
}

// View -------------------------------------------------------------------------

// browserWindow is the window: in the language the settings choose, as
// the main one is.
func browserWindow(b *browser) ggui.Widget {
	lang := ggui.Map(b.m.Prefs, func(p prefs) string { return i18n.Resolve(p.Language) })
	return ggui.Remount(lang, func(_ ggui.Build, code string) ggui.Widget {
		i18n.Set(code)
		return browserView(b)
	})
}

func browserView(b *browser) ggui.Widget {
	m := b.m
	all := ggui.Derived(func(read ggui.Read) []fileItem {
		return b.children(dirItem(b.node, read.Get(b.Path)))
	})
	rows := ggui.Derived(func(read ggui.Read) []fileItem { return matching(read.Get(all), read.Get(b.Query)) })
	const rowH = 28.0
	hits := &fileTreeHits{rowH: rowH}
	tree := ui.Tree(rows, func(it fileItem) string { return it.Key }, b.children,
		func(item ggui.Readable[fileItem]) ggui.Widget {
			it := signal.Peek(item)
			if it.Stub {
				return muted(widget.Text(it.Name).Size(13).NoWrap().Ellipsis())
			}
			return hits.wrapRow(browserRow(b, it), it)
		}).
		RowName(func(it fileItem) string { return it.Name }).
		RowHeight(rowH).Height(fileTreeVirtualHeight).Indent(16).
		BindExpanded(b.Open).
		OnToggle(func(it fileItem, open bool) {
			if open {
				m.loadDir(it.Node, it.Path, false)
			}
		}).
		BindSelected(b.Sel).
		OnSelect(b.tap).
		Name(T("Files"))

	columns := widget.Box(widget.Row(
		widget.Expanded(columnButton(b, T("Name"), sortName, 0)),
		widget.Box(columnButton(b, T("Size"), sortSize, 1)).Width(sizeColumn),
		widget.Box(columnButton(b, T("Modified"), sortMod, 0)).Width(modColumn),
	).Gap(8)).Pad(3, 17, 3, 37)
	// A folder with nothing in it, or nothing the filter matches, says so.
	empty := ggui.Map(rows, func(r []fileItem) bool { return len(r) == 0 })
	content := ggui.If(empty, func() ggui.Widget {
		return emptyFolder(signal.Peek(b.Query) != "" && len(signal.Peek(all)) > 0)
	}).Else(func() ggui.Widget {
		return widget.Padding(hits.wrapTree(tree), 4, 0, 4, 8)
	})
	var list ggui.Widget = widget.Column(columns, hline(), widget.Expanded(content)).Stretch()
	// A drop over the list says where it goes.
	list = ggui.View(b.DropOver, func(over bool) ggui.Widget {
		if over {
			return widget.Box(list).Border(2, skin.AccentBright)
		}
		return list
	})
	// Rows and empty list area share one ContextMenuAt to avoid mounting a
	// ContextMenuWidget per row.
	here := func() fileItem { return dirItem(b.node, signal.Peek(b.Path)) }
	body := ui.ContextMenuAt(hits.wrapScope(widget.Pointer(list).OnDropHover(signal.Setter(b.DropOver)).OnDrop(b.dropHere)), func(localAt ggui.Point) []ui.MenuEntry {
		if it, ok := hits.rowAt(localAt); ok {
			return browserMenuItems(b, it)
		}
		return append(folderItems(b.m, here(), b.askFile),
			ui.MenuItem(T("Upload files…"), func(turn ggui.UI) { b.uploadFrom(turn.Peek(b.Path)) }),
			ui.MenuSeparator(),
			ui.MenuItem(T("Refresh"), signal.Action(b.refresh)),
		)
	}).Name(T("File actions"))

	return widget.Stack(
		widget.Box(widget.Column(
			browserToolbar(b),
			hline(),
			widget.Expanded(widget.Row(browserPlaces(b), vline(), widget.Expanded(body)).Stretch()),
			hline(),
			browserStatus(b, all),
		).Stretch()).Fill(skin.SolidBg),
		b.Ops.dialogs(b.submitFile),
	).Expand()
}

// The widths of the list's size and modified columns.
const (
	sizeColumn = 80
	modColumn  = 130
)

func columnHead(label string, align float64) ggui.Widget {
	return widget.Text(label).Size(11.5).Color(skin.ExtraMuted).Weight(ggui.WeightMedium).NoWrap().Align(align)
}

// browserRow is a file's row: its name, size and when it last changed, and
// its menu. A folder's row takes files dropped on it.
func browserRow(b *browser, it fileItem) ggui.Widget {
	size, mod := "", ""
	if !it.Dir {
		size = byteSize(it.Size)
	}
	if !it.Mod.IsZero() {
		mod = it.Mod.Local().Format("2006-01-02 15:04")
	}
	lead := fileTypeIcon(it.Name, it.Dir, false).Size(15)
	label := widget.Text(it.Name).Size(13).NoWrap().Ellipsis()
	if strings.HasPrefix(it.Name, ".") {
		label = label.Color(skin.Muted)
	}
	var row ggui.Widget = widget.Row(
		widget.Expanded(widget.Row(lead, widget.Expanded(label)).Gap(8)),
		widget.Box(widget.Text(size).Size(12).Color(skin.Muted).NoWrap().Align(1)).Width(sizeColumn),
		widget.Box(widget.Text(mod).Size(12).Color(skin.Muted).NoWrap()).Width(modColumn),
	).Gap(8)
	if it.Dir {
		row = litDrop(row, nil, func(paths []string) {
			signal.Set(b.DropOver, false)
			b.upload(it.Path, paths)
		})
	}
	return row
}

// browserMenuItems builds the context menu entries for a remote file row.
func browserMenuItems(b *browser, it fileItem) []ui.MenuEntry {
	m := b.m
	folder := folderOf(it)
	items := []ui.MenuEntry{
		ui.MenuItem(T("Open"), func(ggui.UI) { b.activate(it) }),
	}
	if it.Dir {
		items = append(items, ui.MenuItem(T("New session here…"), func(ggui.UI) { m.openNew(b.node, it.Path); m.window.Focus() }))
	}
	items = append(items,
		ui.MenuSeparator(),
		ui.MenuItem(T("Download"), func(ggui.UI) { b.download(it, downloadsDir()) }),
		ui.MenuItem(T("Download to…"), func(ggui.UI) { b.downloadTo(it) }),
		ui.MenuItem(Tf("Upload files to %s…", folder.Name), func(ggui.UI) { b.uploadFrom(folder.Path) }),
		ui.MenuSeparator(),
		ui.MenuItem(T("Copy path"), func(ggui.UI) { ggui.CurrentClipboard().Write(it.Path) }),
		ui.MenuItem(T("Insert path in the message"), func(ggui.UI) { m.insertPath("", it.Path) }),
		ui.MenuSeparator(),
	)
	items = append(items, clipItems(m, it)...)
	items = append(items, ui.MenuSeparator())
	items = append(items, folderItems(m, folder, b.askFile)...)
	items = append(items,
		ui.MenuItem(T("Rename…"), func(ggui.UI) { b.askFile(protocol.FileRename, it) }),
		ui.MenuSeparator(),
		ui.MenuItem(T("Delete…"), func(ggui.UI) { b.askFile(protocol.FileDelete, it) }),
	)
	return items
}

func browserToolbar(b *browser) ggui.Widget {
	m := b.m
	nav := navButtons(b.navigator)
	crumbs := ggui.View(b.Path, func(p string) ggui.Widget { return pathCrumbs(p, b.goTo) })
	hidden := hiddenFilesToggle(m)
	where := widget.Row(icon("hard-drive").Size(14).Color(skin.Muted),
		muted(widget.Text(nodeName(m.sessions.peekNodes(), b.node)).Size(12.5).NoWrap())).Gap(6)
	return widget.Box(widget.Row(
		nav,
		iconButton("house", T("Home"), b.goHome),
		widget.Expanded(crumbs),
		where,
		filterField(b),
		hidden,
		iconButton("folder-plus", T("New folder…"), func() { b.askFile(protocol.FileMkdir, dirItem(b.node, signal.Peek(b.Path))) }),
		iconButton("upload", T("Upload files…"), func() { b.uploadFrom(signal.Peek(b.Path)) }),
		iconButton("refresh-cw", T("Refresh"), b.refresh),
	).Gap(4)).Pad(8, 12).Height(48)
}

// pathCrumbs is the path of a folder shown, each folder of it a button
// that goes there.
func pathCrumbs(p string, goTo func(string)) ggui.Widget {
	sep := pathSep(p)
	var parts []ggui.Widget
	at := ""
	segs := strings.Split(strings.TrimSuffix(p, sep), sep)
	for i, seg := range segs {
		switch {
		case i == 0 && seg == "": // the root of a Unix path
			at = sep
			seg = sep
		case i == 0 && strings.HasSuffix(seg, ":"): // a Windows drive, whose root has the separator
			at = seg + sep
		case at == "" || strings.HasSuffix(at, sep):
			at += seg
		default:
			at += sep + seg
		}
		if i > 0 && segs[0] != "" || i > 1 {
			parts = append(parts, muted(widget.Text("›").Size(12.5)))
		}
		target := at
		text := widget.Text(seg).Size(12.5).NoWrap()
		if i == len(segs)-1 {
			text = text.Weight(ggui.WeightMedium)
		} else {
			text = text.Color(skin.Muted)
		}
		parts = append(parts, ui.ButtonWith(text, func(ggui.UI) { goTo(target) }).Ghost().Pad(3, 5).Radius(5).Name(target))
	}
	return widget.Scroll(widget.Row(parts...).Gap(1)).Horizontal().Bar(color.Transparent).FollowEnd()
}

// browserStatus is the bar under the list: how many items, a copy under
// way, or what came of the last.
func browserStatus(b *browser, rows ggui.Readable[[]fileItem]) ggui.Widget {
	// How many folders and files there are, or of the row chosen, what
	// it is.
	count := ggui.Derived(func(read ggui.Read) string {
		r := read.Get(rows)
		if len(r) == 1 && r[0].Stub {
			return r[0].Name
		}
		if sel := read.Get(b.Sel); sel != "" {
			if i := slices.IndexFunc(r, func(it fileItem) bool { return it.Key == sel }); i >= 0 {
				it := r[i]
				if it.Dir {
					return it.Name
				}
				return it.Name + " · " + byteSize(it.Size)
			}
		}
		dirs := 0
		for _, it := range r {
			if it.Dir {
				dirs++
			}
		}
		return Tf("%d folders, %d files", dirs, len(r)-dirs)
	})
	return ggui.Reactive(func() ggui.Widget {
		var left ggui.Widget = muted(widget.TextOf(count).Size(12).NoWrap())
		var right []ggui.Widget
		switch busy, note := signal.Get(b.Busy), signal.Get(b.Status); {
		case busy != "":
			left = widget.Row(icon("loader-circle").Size(13).Color(skin.Muted), muted(widget.Text(busy).Size(12).NoWrap().Ellipsis())).Gap(6)
			right = append(right, ui.Button(T("Cancel"), signal.Action(b.stop)).Ghost().Pad(3, 8))
		case note.Text != "":
			left = widget.Text(note.Text).Size(12).NoWrap().Ellipsis()
			if note.Reveal != "" {
				right = append(right, ui.Button(fileManagerLabel(), func(ggui.UI) { revealPathAsync(note.Reveal) }).Ghost().Pad(3, 8))
			}
			right = append(right, iconButton("x", T("Dismiss"), func() { b.say("", "") }))
		}
		return widget.Box(widget.Row(append([]ggui.Widget{widget.Expanded(left)}, right...)...).Gap(6)).Pad(4, 12).Height(32)
	})
}
