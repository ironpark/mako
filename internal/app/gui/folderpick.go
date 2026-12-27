package gui

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The New session dialog picks a working directory on the node the
// session will run on: this machine's in its own folder dialog, another
// node's in one of mako's own laid out as the desktop's is, over the form,
// browsing that node's folders through the daemons. The folders the
// node's sessions have run in are offered in the form at a tap, and in
// the picker's sidebar.

// folderPick is the folder picker, while it shows.
type folderPick struct {
	On    *ggui.StateValue[bool]
	Owner *ggui.StateValue[string] // "" for main window, or a Space window's spaceID
	Node  string
	Home  string // the node's home folder, as it writes it
	*navigator
	Sel     *ggui.StateValue[string] // the folder chosen, by key
	Address *ggui.StateValue[string] // the path typed in the address field
	Err     *ggui.StateValue[string]
	Naming  *ggui.StateValue[bool]   // a new folder's name is being typed
	NewName *ggui.StateValue[string] // and the name
	taps    taps
	pickGen uint64
	// done takes the folder chosen, "" for none, once the picker closes:
	// back to the dialog it was opened over.
	done func(dir string)
}

func newFolderPick(m *model) *folderPick {
	p := &folderPick{
		On:      ggui.State(false),
		Owner:   ggui.State(""),
		Sel:     ggui.State(""),
		Address: ggui.State(""),
		Err:     ggui.State(""),
		Naming:  ggui.State(false),
		NewName: ggui.State(""),
	}
	p.navigator = newNavigator("", func(dir string) {
		signal.Set(p.Sel, "")
		signal.Set(p.Err, "")
		signal.Set(p.Address, dir)
		m.loadDir(p.Node, dir, true)
	})
	return p
}

// pickFolder shows the picker for the folder of l's session, through the
// daemons, for the node l names, at the folder it names, else the node's
// home.
func (m *model) pickFolder(l *launchState) {
	f := signal.Peek(l.Form)
	m.pickFolderFor(ggui.State(false), f.NodeID, f.Project, signal.Setter(l.Err), l.setProject)
}

// pickFolderFor shows the picker for a folder on node, at start, else the
// node's home, in place of the dialog over, which comes back as it
// closes; done takes the folder chosen, "" for none. Why it cannot open
// goes to fail.
func (m *model) pickFolderFor(over *ggui.StateValue[bool], node, start string, fail func(string), done func(dir string)) {
	m.pickFolderOver("", func() { signal.Set(over, false) }, func() { signal.Set(over, true) }, node, start, fail, done)
}

func (m *model) pickFolderOver(owner string, hide, restore func(), node, start string, fail func(string), done func(dir string)) {
	p := m.Pick
	if err := m.canTransfer(node); err != nil { // its ListDir does not read ~
		fail(nodeErr(err))
		return
	}
	p.pickGen++
	gen := p.pickGen
	p.done = nil
	signal.Set(p.On, false)
	signal.Set(p.Owner, owner)
	if hide != nil {
		hide()
	}
	abort := func(why string) {
		if p.pickGen != gen {
			return
		}
		p.done = nil
		signal.Set(p.On, false)
		fail(why)
		if restore != nil {
			restore()
		}
	}
	m.resolveHome(node, "~", func(home string) {
		if p.pickGen != gen {
			return
		}
		p.Node, p.Home = node, home
		signal.Set(p.Naming, false)
		m.loadDir(p.Node, home, false) // for the sidebar's places in it
		start := strings.TrimSpace(start)
		if start == "" {
			start = home
		} else if !isAbsPath(start) {
			start = sshremote.ExpandRemotePath(start, home)
		}
		p.reset(start)
		p.done = func(dir string) {
			done(dir)
			if restore != nil {
				restore()
			}
		}
		signal.Set(p.On, true)
	}, abort)
}

// isAbsPath reports whether p is absolute on a node of either kind.
func isAbsPath(p string) bool {
	return sshremote.IsRemoteAbsPath(p)
}

// closePicker goes back to the dialog it was opened over, with dir in it
// unless it is "".
func (m *model) closePicker(dir string) {
	done := m.Pick.done
	m.Pick.done = nil
	signal.Set(m.Pick.On, false)
	if done != nil {
		done(dir)
	}
	m.pruneDirs()
}

// picked is the folder the picker would choose: the one selected, else
// the one shown.
func (p *folderPick) picked() string {
	if sel := signal.Get(p.Sel); sel != "" {
		_, dir := splitKey(sel)
		return dir
	}
	return signal.Get(p.Path)
}

// makeFolder makes the folder named in the picker's field, in the folder
// shown, and goes into it.
func (m *model) makeFolder() {
	p := m.Pick
	name := strings.TrimSpace(signal.Peek(p.NewName))
	if why := validName(name); why != "" {
		signal.Set(p.Err, why)
		return
	}
	dir := joinPath(signal.Peek(p.Path), name)
	req := &protocol.FileOp{NodeId: m.remoteID(p.Node), Op: protocol.FileMkdir, Path: dir}
	fetch(m, 15*time.Second, func(ctx context.Context, c *client.Client) (*protocol.File, error) {
		return c.FileOp(ctx, req)
	}, func(_ *protocol.File, err error) {
		if err != nil {
			signal.Set(p.Err, nodeErr(err))
			return
		}
		signal.Set(p.Naming, false)
		p.goTo(dir)
	})
}

// place is a folder the picker's sidebar offers.
type place struct {
	Icon, Name, Path string
}

// places are the sidebar's sections: the home folder and the usual ones
// in it, the folders sessions ran in, and the root of the node's disk.
func (m *model) places(p *folderPick) (favorites, recent, locations []place) {
	favorites = []place{{"house", baseName(p.Home), p.Home}}
	have := map[string]bool{}
	for _, e := range signal.Get(m.files.Dirs)[dirKey(p.Node, p.Home)].Entries {
		have[e.GetName()] = e.GetDir()
	}
	for _, name := range []string{"Desktop", "Documents", "Downloads", "Projects"} {
		if have[name] {
			favorites = append(favorites, place{"folder", name, joinPath(p.Home, name)})
		}
	}
	for _, dir := range m.recentFolders(p.Node, 5) {
		recent = append(recent, place{"folder", baseName(dir), dir})
	}
	root := "/"
	if len(p.Home) >= 3 && p.Home[1] == ':' {
		root = p.Home[:3]
	}
	locations = []place{{"hard-drive", nodeName(m.sessions.nodes(), p.Node), root}}
	return favorites, recent, locations
}

// folderPickerDialog is the picker, over the main window.
func folderPickerDialog(m *model) ggui.Widget {
	return folderPickerDialogFor(m, "")
}

// folderPickerDialogFor renders the folder picker only in the window matching
// owner ("" for the main window, or sw.spaceID for a Space window).
func folderPickerDialogFor(m *model, owner string) ggui.Widget {
	p := m.Pick
	open := ggui.Bind(func(read ggui.Read) bool {
		return read.Get(p.On) && read.Get(p.Owner) == owner
	}, func(turn ggui.UI, v bool) {
		if !v && turn.Peek(p.Owner) == owner {
			m.closePicker("")
		}
	})
	// Closed by Escape or a tap outside, it goes back to the dialog it was
	// opened over, as its buttons do.
	was := false
	signal.Watch(open, func(on bool) {
		if was && !on && signal.Peek(p.Owner) == owner && !signal.Peek(p.On) && p.done != nil {
			m.closePicker("")
		}
		was = on
	})
	return ggui.If(open, func() ggui.Widget {
		return surface.Present(open, ui.Dialog(Tf("Choose a folder on %s", nodeName(m.sessions.peekNodes(), p.Node)), skin.ScrollControls(folderPicker(m))).Width(760))
	})
}

func folderPicker(m *model) ggui.Widget {
	p := m.Pick
	toolbar := widget.Row(
		navButtons(p.navigator),
		widget.Expanded(ui.TextField(p.Address).Name(T("Folder")).OnSubmit(func(dir string) {
			p.goTo(strings.TrimSpace(dir))
		})),
		hiddenFilesToggle(m),
	).Gap(6)
	body := widget.Row(
		widget.Box(skin.Scroll(pickerSidebar(m))).Width(170),
		vline(),
		widget.Expanded(pickerList(m)),
	).Stretch()
	hasErr := ggui.Map(p.Err, func(s string) bool { return s != "" })
	return widget.Column(
		toolbar,
		widget.Box(body).Height(340).Border(1, skin.Border).Radius(8),
		ggui.If(hasErr, func() ggui.Widget { return widget.TextOf(p.Err).Size(12).Color(skin.DotDown) }),
		pickerFooter(m),
	).Gap(12).Stretch()
}

// pickerSidebar is the places, in sections, the folder shown lit.
func pickerSidebar(m *model) ggui.Widget {
	p := m.Pick
	return ggui.Reactive(func() ggui.Widget {
		favorites, recent, locations := m.places(p)
		cur := signal.Get(p.Path)
		var rows []ggui.Widget
		section := func(title string, list []place) {
			if len(list) == 0 {
				return
			}
			rows = append(rows, widget.Box(widget.Text(title).Size(11).Weight(ggui.WeightMedium).Color(skin.ExtraMuted)).Pad(10, 10, 4, 10))
			for _, pl := range list {
				lead := icon(pl.Icon).Size(14).Color(skin.Muted)
				var row ggui.Widget = widget.Row(lead, widget.Expanded(widget.Text(pl.Name).Size(12.5).NoWrap().Ellipsis())).Gap(8)
				btn := ui.ButtonWith(row, func(ggui.UI) { p.goTo(pl.Path) }).Ghost().Pad(5, 10).Radius(6).Name(pl.Path)
				if pl.Path == cur {
					rows = append(rows, widget.Box(btn).Fill(skin.Surface3).Radius(6))
					continue
				}
				rows = append(rows, btn)
			}
		}
		section(T("Favorites"), favorites)
		section(T("Recent"), recent)
		section(T("Locations"), locations)
		return widget.Box(widget.Column(rows...).Gap(1).Stretch()).Pad(4, 6, 8, 6)
	})
}

// pickerList is the folder shown: its folders, which open on a second
// tap, and its files, dimmed, which cannot be chosen.
func pickerList(m *model) ggui.Widget {
	p := m.Pick
	rows := ggui.Derived(func(read ggui.Read) []fileItem { return m.children(dirItem(p.Node, read.Get(p.Path))) })
	tree := ui.Tree(rows, func(it fileItem) string { return it.Key }, func(fileItem) []fileItem { return nil },
		func(item ggui.Readable[fileItem]) ggui.Widget {
			it := signal.Peek(item)
			if it.Stub {
				return muted(widget.Text(it.Name).Size(13).NoWrap().Ellipsis())
			}
			name := widget.Text(it.Name).Size(13).NoWrap().Ellipsis()
			lead := fileTypeIcon(it.Name, it.Dir, false).Size(15)
			mod := ""
			if !it.Mod.IsZero() {
				mod = it.Mod.Local().Format("2006-01-02 15:04")
			}
			modText := widget.Text(mod).Size(12).Color(skin.Muted).NoWrap()
			if !it.Dir {
				name, modText = name.Color(skin.ExtraMuted), modText.Color(skin.ExtraMuted)
				lead = lead.Color(skin.ExtraMuted)
			}
			return widget.Row(
				widget.Expanded(widget.Row(lead, widget.Expanded(name)).Gap(8)),
				widget.Box(modText).Width(modColumn),
			).Gap(12)
		}).
		RowName(func(it fileItem) string { return it.Name }).
		RowHeight(26).Height(fileTreeVirtualHeight).Chevrons(false).
		BindSelected(p.Sel).
		OnSelect(func(it fileItem) {
			switch {
			case it.Stub:
			case !it.Dir: // a file is not a working directory
				signal.Set(p.Sel, "")
			case p.taps.again(it.Key):
				p.goTo(it.Path)
			}
		}).
		Name(T("Folders"))
	head := widget.Box(widget.Row(
		widget.Expanded(columnHead(T("Name"), 0)),
		widget.Box(columnHead(T("Modified"), 0)).Width(modColumn),
	).Gap(12)).Pad(6, 18, 6, 14)
	return widget.Column(head, hline(), widget.Expanded(widget.Padding(tree, 4, 0, 4, 6))).Stretch()
}

// pickerFooter is New Folder on the left, and Cancel and Choose on the
// right, as the desktop's dialogs have them; while a new folder is named,
// its field takes the left.
func pickerFooter(m *model) ggui.Widget {
	p := m.Pick
	var nameFocus ggui.FocusRef
	left := ggui.View(p.Naming, func(naming bool) ggui.Widget {
		if !naming {
			return ui.Button(T("New folder"), func(turn ggui.UI) {
				turn.Set(p.NewName, "")
				turn.Set(p.Err, "")
				turn.Set(p.Naming, true)
				nameFocus.Focus()
			}).Outline()
		}
		field := ui.TextField(p.NewName).Placeholder(T("Folder name")).Name(T("Folder name")).
			OnKey(func(ev ggui.KeyEvent) bool {
				if ev.Key == ggui.KeyEscape && ev.Mods == (ggui.Mods{}) {
					signal.Set(p.Naming, false)
					return true
				}
				return false
			}).
			OnSubmit(func(string) { m.makeFolder() })
		return widget.Row(
			widget.Box(nameFocus.Attach(field)).Width(200),
			ui.Button(T("Create"), signal.Action(m.makeFolder)).Outline(),
			iconButton("x", T("Cancel"), func() { signal.Set(p.Naming, false) }),
		).Gap(6)
	})
	chosen := ggui.Derived(func(read ggui.Read) string { return baseName(p.picked()) })
	return widget.Row(
		left,
		widget.Spacer(),
		ui.Button(T("Cancel"), func(ggui.UI) { m.closePicker("") }).Outline(),
		ui.ButtonWith(widget.TextOf(ggui.Map(chosen, func(name string) string { return Tf("Choose %s", name) })).Size(13).NoWrap(),
			func(ggui.UI) { m.closePicker(signal.Untrack(p.picked)) }).Name(T("Choose")),
	).Gap(8)
}

// recentFolders are the folders the node's sessions have run in, most
// recent first, at most max of them.
func (m *model) recentFolders(node string, max int) []string {
	var out []string
	projects := signal.Get(m.Prefs).Projects
	for i := len(projects) - 1; i >= 0 && len(out) < max; i-- {
		if r := projects[i]; r.Node == node && !slices.Contains(out, r.Path) {
			out = append(out, r.Path)
		}
	}
	return out
}
