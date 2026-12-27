package gui

import (
	"context"
	"image/color"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/codeedit"
	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A file opened from the Files tab shows as a tab of its own, beside the
// terminals and arranged into panes as they are: the whole file, read
// through its node's daemon, in an editor that saves it back with ⌘S.
//
// A file tab's ID is docPrefix, the node and the path; anything else in
// m.Tabs is a session.

// docTabID is the tab of a file on a node.
func docTabID(node, path string) string { return docPrefix + dirKey(node, path) }

// docEditMax is the largest file opened for editing; a larger one shows
// its start, read-only.
const docEditMax = 4 << 20

// docInfo is what the window shows of an open file: the tab, the header
// and the banner over the editor.
type docInfo struct {
	Node, Path string
	Root       fileRoot // the project it was opened from, which the panels keep showing
	Loading    bool
	Err        string // why it could not be read
	SaveErr    string // why the last save failed
	Changed    bool   // the last save found it changed on disk since it was read
	Stale      bool   // it changed on disk while edited, unsaved
	Binary     bool
	Truncated  bool
	Size       int64
	Dirty      bool // edited since it was read or saved
	Saving     bool
	// Preview says the tab only previews the file: the next file the Files
	// tab opens takes its place, until it is edited, opened again or its
	// tab is double-clicked, which keep it.
	Preview bool
	// Reads counts which reading of a PDF shows, for its pages to be made
	// again for another.
	Reads int
}

// Name is the file's name.
func (d docInfo) Name() string { return baseName(d.Path) }

// ReadOnly reports whether the file is shown but not edited.
func (d docInfo) ReadOnly() bool { return d.Truncated || d.Binary || d.PDF() }

type (
	codeEditor = codeedit.Editor
	styleSpan  = codeedit.StyleSpan
)

func runeCells(r rune) int { return codeedit.RuneCells(r) }

func pick[T any](cond bool, a, b T) T {
	if cond {
		return a
	}
	return b
}

// document is an open file's text, kept on the window's goroutine.
type document struct {
	text  *ggui.StateValue[string]
	saved string    // the text as last read or saved
	mod   time.Time // the file's ModTime then
	// editor is kept across the tab being hidden and shown, so its caret,
	// selection, scroll and undo stay.
	editor *codeEditor
	crlf   bool // its lines end in CR LF, as read
	// preview shows a Markdown file rendered rather than its source.
	preview  *ggui.StateValue[bool]
	mdFind   *mdview.Finder
	diagrams map[int]*ggui.StateValue[mdview.DiagramView]
	folds    map[int]*ggui.StateValue[bool] // whether its preview's details are open, in order
	line     int                            // the line to put the caret on once read, 0 for none
	// checking is set while its node is asked whether it changed; staleMod
	// is the ModTime the user was told of, so they are told once.
	checking bool
	staleMod time.Time
	// pdf is a PDF as last read, nil before that; reads counts the
	// readings of it begun.
	pdf   *pdfFile
	reads int
	// reading is set while the last of them is under way, and recheck
	// when a change was to be looked for meanwhile.
	reading, recheck bool
}

// docCheckEvery is how often an open file that shows is looked at for a
// change on disk, by an agent or another editor.
const docCheckEvery = 2 * time.Second

// checkDoc asks the node whether an open file changed on disk since it was
// read or saved: one unedited is read again, and of one edited the banner
// tells.
func (m *model) checkDoc(id string) {
	d, ok := m.doc(id)
	doc := m.layout.docModel(id)
	if doc != nil && doc.reading {
		doc.recheck = true
		return
	}
	if !ok || doc == nil || doc.checking || d.Loading || d.Saving || d.Err != "" || d.Binary || doc.mod.IsZero() {
		return
	}
	doc.checking = true
	req := &protocol.ReadFile{NodeId: m.remoteID(d.Node), Path: d.Path, Max: 1}
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.File, error) {
		return c.ReadFile(ctx, req)
	}, func(f *protocol.File, err error) {
		doc.checking = false
		d, ok := m.doc(id)
		if err != nil || !ok || m.layout.docModel(id) != doc || d.Loading || d.Saving {
			return
		}
		mod := protocol.TimeOf(f.GetModTime())
		if mod.IsZero() || mod.Equal(doc.mod) || mod.Equal(doc.staleMod) {
			return
		}
		if !d.Dirty {
			m.rereadDoc(id)
			return
		}
		doc.staleMod = mod
		m.updateDoc(id, func(d *docInfo) { d.Stale = true })
	})
}

func (m *model) doc(id string) (docInfo, bool) {
	return m.layout.docInfo(id)
}

func (m *model) updateDoc(id string, fn func(*docInfo)) {
	m.layout.updateDocInfo(id, fn)
}

func (m *model) showTabIn(sw *spaceWindowState, id string) {
	if sw == nil {
		m.showTab(id)
		return
	}
	if sw.sidebarPage != nil && signal.Peek(sw.sidebarPage) != "" {
		signal.Set(sw.sidebarPage, "")
	}
	signal.Set(sw.focusGroup, m.activateTabInKey(sw.peekLayoutKey(), signal.Peek(sw.focusGroup), id))
}

// openFile shows a file in a tab of its own, reading it the first time,
// and keeps the tab if it was a preview.
func (m *model) openFile(it fileItem) {
	m.openFileIn(nil, it)
}

// openFileIn opens a file tab in sw (or the main window when sw == nil).
func (m *model) openFileIn(sw *spaceWindowState, it fileItem) {
	id := m.ensureDoc(it, signal.Untrack(func() fileRoot { return m.filesRootIn(sw) }))
	m.keepDoc(id)
	m.showTabIn(sw, id)
}

// previewFileIn opens or previews a file tab in sw (or the main window when sw == nil).
func (m *model) previewFileIn(sw *spaceWindowState, it fileItem) {
	if sw == nil {
		m.previewFile(it)
		return
	}
	id := m.ensureDoc(it, signal.Untrack(func() fileRoot { return m.filesRootIn(sw) }))
	m.showTabIn(sw, id)
}

// previewFile shows a file chosen in the Files tab, as editors do: in the
// current pane's preview tab, which it takes from the file there unless
// that was kept. A file opened already shows in its tab; one previewed
// already, chosen again, is kept.
func (m *model) previewFile(it fileItem) {
	id := docTabID(it.Node, it.Path)
	if d, ok := m.doc(id); ok && m.layout.hasTab(id) {
		if d.Preview {
			m.keepDoc(id)
		}
		m.showTab(id)
		return
	}
	old := m.previewTab()
	id = m.ensureDoc(it, signal.Untrack(m.filesRoot))
	m.updateDoc(id, func(d *docInfo) { d.Preview = true })
	if old != "" && old != id {
		m.replaceTab(old, id)
		m.forgetUnusedDoc(old)
	}
	m.showTab(id)
}

// previewTab is the current pane's file tab that previews, "" for none.
func (m *model) previewTab() string {
	g := m.layout.focusedPane()
	if g == nil {
		return ""
	}
	docs := signal.Peek(m.layout.Docs)
	for _, id := range g.Tabs {
		if d, ok := docs[id]; ok && d.Preview && !d.Dirty {
			return id
		}
	}
	return ""
}

// keepDoc makes a file's preview tab its own.
func (m *model) keepDoc(id string) {
	if d, ok := m.doc(id); ok && d.Preview {
		m.updateDoc(id, func(d *docInfo) { d.Preview = false })
	}
}

// ensureDoc opens a file for a tab, under the project root, reading it
// unless it is open already, edits and all, and returns the tab's ID.
func (m *model) ensureDoc(it fileItem, root fileRoot) string {
	id := docTabID(it.Node, it.Path)
	if _, ok := m.doc(id); ok {
		return id
	}
	m.layout.docs[id] = &document{text: ggui.State(""), preview: ggui.State(false)}
	next := maps.Clone(signal.Peek(m.layout.Docs))
	next[id] = docInfo{Node: it.Node, Path: it.Path, Root: root, Loading: true}
	signal.Set(m.layout.Docs, next)
	if !isPDF(it.Path) {
		m.readDoc(id) // a PDF is read once its tab shows
	}
	return id
}

// openFileAt opens a file with its caret at a line, from 1. When jumping to a
// specific line in a Markdown file currently in Preview mode, it switches back
// to source/edit mode so the line jump is immediately visible.
func (m *model) openFileAt(it fileItem, line int) {
	m.openFileAtIn(nil, it, line)
}

// openFileAtIn opens a file at a 1-based line in sw (or the main window when sw == nil).
func (m *model) openFileAtIn(sw *spaceWindowState, it fileItem, line int) {
	m.openFileIn(sw, it)
	id := docTabID(it.Node, it.Path)
	if doc := m.layout.docModel(id); doc != nil {
		if line > 0 && doc.preview != nil && signal.Peek(doc.preview) {
			signal.Set(doc.preview, false)
		}
		doc.line = line
		m.goToLine(id)
	}
}

// goToLine moves a file's caret to the line asked for, once its text is
// read and its editor made.
func (m *model) goToLine(id string) {
	doc := m.layout.docModel(id)
	d, _ := m.doc(id)
	if doc == nil || doc.line == 0 || doc.editor == nil || d.Loading {
		return
	}
	doc.editor.GoToLine(doc.line)
	doc.line = 0
}

// readDoc reads an open file from its node, replacing what the editor
// holds.
func (m *model) readDoc(id string) { m.loadDoc(id, false) }

// rereadDoc reads an open file not edited again, as one changed on disk
// is. Edits made while it was being read are kept, and the banner tells
// of the change instead, as checkDoc does of a file edited before.
func (m *model) rereadDoc(id string) { m.loadDoc(id, true) }

func (m *model) loadDoc(id string, keepEdits bool) {
	d, ok := m.doc(id)
	orig := m.layout.docModel(id)
	if !ok || orig == nil {
		return
	}
	if d.PDF() {
		m.loadPDF(id)
		return
	}
	req := &protocol.ReadFile{NodeId: m.remoteID(d.Node), Path: d.Path, Max: docEditMax}
	fetch(m, 20*time.Second, func(ctx context.Context, c *client.Client) (*protocol.File, error) {
		return c.ReadFile(ctx, req)
	}, func(f *protocol.File, err error) {
		doc := m.layout.docModel(id)
		if doc != orig {
			return // closed or reopened meanwhile
		}
		if keepEdits && signal.Peek(doc.text) != doc.saved {
			if err == nil {
				doc.staleMod = protocol.TimeOf(f.GetModTime())
				m.updateDoc(id, func(d *docInfo) { d.Stale = true })
			}
			return
		}
		if err == nil && !f.GetBinary() {
			doc.saved, doc.mod = string(f.GetData()), protocol.TimeOf(f.GetModTime())
			doc.crlf = strings.Contains(doc.saved, "\r\n")
			signal.Set(doc.text, doc.saved)
			if doc.editor != nil {
				m.syncEditor(id)
			}
		}
		m.updateDoc(id, func(d *docInfo) {
			*d = docInfo{Node: d.Node, Path: d.Path, Root: d.Root, Preview: d.Preview, Binary: f.GetBinary(), Truncated: f.GetTruncated(), Size: f.GetSize()}
			if err != nil {
				d.Err = err.Error()
			}
		})
		m.goToLine(id)
	})
}

// docEdited follows an edit, marking the file dirty or clean again. An
// edit keeps a preview's tab.
func (m *model) docEdited(id, text string) {
	doc := m.layout.docModel(id)
	if doc == nil {
		return
	}
	dirty := text != doc.saved
	if d, ok := m.doc(id); ok && (d.Dirty != dirty || dirty && d.Preview) {
		m.updateDoc(id, func(d *docInfo) {
			d.Dirty = dirty
			if dirty {
				d.Preview = false
			}
		})
	}
}

// saveDoc writes the editor's text back to the file. Unless force is set,
// a file changed on disk since it was read is left alone and the banner
// asks whether to overwrite it.
func (m *model) saveDoc(id string, force bool) {
	d, ok := m.doc(id)
	doc := m.layout.docModel(id)
	if !ok || doc == nil || d.Saving || d.Loading || d.ReadOnly() || d.Err != "" {
		return
	}
	text := signal.Peek(doc.text)
	req := &protocol.WriteFile{NodeId: m.remoteID(d.Node), Path: d.Path, Data: []byte(text), ModTime: protocol.Time(doc.mod)}
	if force {
		req.ModTime = nil
	}
	orig := doc
	m.updateDoc(id, func(d *docInfo) { d.Saving = true })
	fetch(m, 20*time.Second, func(ctx context.Context, c *client.Client) (*protocol.File, error) {
		return c.WriteFile(ctx, req)
	}, func(f *protocol.File, err error) {
		doc := m.layout.docModel(id)
		if doc != orig {
			return
		}
		if err == nil {
			doc.saved, doc.mod = text, protocol.TimeOf(f.GetModTime())
		}
		dirty := signal.Peek(doc.text) != doc.saved
		m.updateDoc(id, func(d *docInfo) {
			d.Saving, d.Dirty, d.SaveErr, d.Changed = false, dirty, "", false
			d.Size = f.GetSize()
			switch {
			case protocol.HasCode(err, protocol.CodeChanged):
				d.Changed = true
			case err != nil:
				d.SaveErr = err.Error()
			default:
				d.Stale = false
			}
		})
		if err == nil && !dirty && !slices.Contains(m.allTabs(), id) {
			m.forgetDoc(id)
		}
	})
}

// askCloseDoc closes a file's tab, asking first when it has unsaved
// changes.
func (m *model) askCloseDoc(id string) {
	if d, ok := m.doc(id); ok && d.Dirty {
		m.askConfirm(confirmation{
			Title:  T("Close without saving?"),
			Body:   T("Your changes to this file are lost."),
			Action: T("Discard changes"),
			Run:    func() { m.closeDoc(id) },
		})
		return
	}
	m.closeDoc(id)
}

// closeDoc closes a file's tab and, when no other layout has the tab, as a
// space's window may, forgets its text.
func (m *model) closeDoc(id string) {
	m.closeTab(id)
	m.forgetUnusedDoc(id)
}

// forgetUnusedDoc forgets id once no layout holds its tab.
func (m *model) forgetUnusedDoc(id string) {
	if !slices.Contains(m.allTabs(), id) {
		m.forgetDoc(id)
	}
}

// forgetDoc forgets an open file whose tab has gone.
func (m *model) forgetDoc(id string) { m.forgetDocs(id) }

// forgetDocs forgets open files whose tabs have gone in a single signal update.
func (m *model) forgetDocs(ids ...string) {
	if len(ids) == 0 {
		return
	}
	cur := signal.Peek(m.layout.Docs)
	var next map[string]docInfo
	for _, id := range ids {
		m.clearFindForTab(id)
		if doc := m.layout.docModel(id); doc != nil && doc.pdf != nil {
			doc.pdf.doc.Close()
			doc.pdf = nil
		}
		delete(m.layout.docs, id)
		if _, ok := cur[id]; ok {
			if next == nil {
				next = maps.Clone(cur)
			}
			delete(next, id)
		}
	}
	if next != nil {
		signal.Set(m.layout.Docs, next)
	}
}

// saveSelected saves the file the current pane shows, as ⌘S does.
func (m *model) saveSelected() {
	if id := m.layout.peekActiveTab(); isDocTab(id) {
		m.saveDoc(id, false)
	}
}

// dirtyDocs are the open files with unsaved changes.
func (m *model) dirtyDocs() []string {
	var out []string
	for id, d := range signal.Peek(m.layout.Docs) {
		if d.Dirty {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// View --------------------------------------------------------------------------

// docTab is a file's tab: its icon, its name, a dot while it has unsaved
// changes, which the close button becomes on hover, as editors show it. A
// preview's name is in italics, and a double click keeps it.
func docTab(m *model, id string, d docInfo, selected, focused bool) ggui.Widget {
	name := d.Name()
	fg := pick[color.Color](selected, skin.Fg, skin.Muted)
	t := ui.EditorTab(name, func() {
		// The bar is drawn again as the first tap shows the tab, so the
		// last tap is kept with the layout state.
		if m.layout.tapTab(id, time.Now()) {
			m.keepDoc(id)
		}
		m.showTab(id)
	}).Icon(icon(fileIconName(name)).Size(14).Color(fg)).
		Status(nil).Selected(selected).Current(focused).Preview(d.Preview).Dirty(d.Dirty).
		OnClose(func() { m.closeTabButton(id) }).CloseName(Tf("Close %s", name))
	return docTabMenu(m, t, "", id, func() { m.closeTabButton(id) })
}

// docView is a file's tab content: a line about the file and the caret,
// a banner while it reads, or when it cannot be edited or saved, and the
// editor, or for Markdown the page it renders.
func docView(m *model, id string, focus func() bool) ggui.Widget {
	return docViewIn(m, "", id, focus)
}

func docViewIn(m *model, owner, id string, focus func() bool) ggui.Widget {
	// Closing a file and opening it again replaces what is behind its tab,
	// maybe before a frame shows that it was gone.
	current := ggui.Derived(func(read ggui.Read) *document {
		read.Get(m.layout.Docs)
		return m.layout.docModel(id)
	})
	return ggui.Remount(current, func(_ ggui.Build, doc *document) ggui.Widget {
		if doc == nil {
			return widget.EmptyBox()
		}
		return docPane(m, owner, id, doc, focus)
	})
}

// docPane is a file's tab in the window owner.
func docPane(m *model, owner, id string, doc *document, focus func() bool) ggui.Widget {
	info := ggui.Derived(func(read ggui.Read) docInfo { return read.Get(m.layout.Docs)[id] })
	state := ggui.Derived(func(read ggui.Read) string {
		d := read.Get(info)
		switch {
		case d.Loading:
			return "loading"
		case d.Err != "":
			return "error"
		case d.PDF():
			return "pdf " + strconv.Itoa(d.Reads)
		case d.Binary:
			return "binary"
		case read.Get(doc.preview) && isMarkdown(d.Name()):
			return "preview"
		}
		return "text"
	})
	body := ggui.Remount(state, func(_ ggui.Build, s string) ggui.Widget {
		d, _ := m.doc(id)
		switch s {
		case "loading":
			return widget.Center(ui.Spinner())
		case "error":
			if d.PDF() {
				return widget.Center(widget.Column(muted(widget.Text(d.Err).Size(13)), m.pdfRetry(id)).Gap(10).Align(widget.AlignCenter))
			}
			return paneNote(d.Err)
		case "binary":
			return paneNote(Tf("A binary file, %s.", byteSize(d.Size)))
		case "preview":
			return ggui.View(doc.text, func(text string) ggui.Widget { return markdownView(m, id, text) })
		}
		if d.PDF() {
			return pdfPages(doc, owner)
		}
		e := m.docEditor(id)
		e.ReadOnly(d.ReadOnly()).AutoFocus(focus() && !m.findActiveFor(owner, id))
		return panePrimaryFocus(m, e.Widget())
	})
	banner := ggui.Reactive(func() ggui.Widget {
		d := signal.Get(info)
		switch {
		case d.Stale && !d.Changed:
			return docBanner(T("The file changed on disk while you edited it."),
				ui.Button(T("Keep mine"), func(ggui.UI) { m.updateDoc(id, func(d *docInfo) { d.Stale = false }) }).Outline(),
				ui.Button(T("Reload"), func(ggui.UI) { m.readDoc(id) }).Outline())
		case d.Changed:
			return docBanner(T("The file changed on disk since it was opened."),
				ui.Button(T("Overwrite"), func(ggui.UI) { m.saveDoc(id, true) }).Outline(),
				ui.Button(T("Reload"), func(ggui.UI) { m.readDoc(id) }).Outline())
		case d.SaveErr != "":
			return docBanner(Tf("Could not save: %s", d.SaveErr), ui.Button(T("Retry"), func(ggui.UI) { m.saveDoc(id, false) }).Outline())
		case d.Truncated:
			return docBanner(Tf("Showing the first %s of %s, read-only.", byteSize(int64(len(doc.saved))), byteSize(d.Size)))
		}
		return widget.EmptyBox()
	})
	d, _ := m.doc(id)
	if d.PDF() && d.Loading && doc.reads == 0 {
		m.loadPDF(id)
	}
	// While it shows, a change on disk is followed: told of by its node,
	// or else looked for.
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		return m.every(docCheckEvery, func() {
			if d, ok := m.doc(id); ok && !m.fileWatched(d.Node) {
				m.checkDoc(id)
			}
		})
	})
	if d.PDF() {
		return pdfPane(m, owner, id, doc, info, body)
	}
	return widget.Column(docStatus(m, id, info, state), hline(), banner,
		widget.Expanded(widget.Stack(body, docFindBar(m, owner, id, state)).Expand())).Stretch()
}

// docEditor is a file's editor, made the first time it shows and kept.
func (m *model) docEditor(id string) *codeEditor {
	doc := m.layout.docModel(id)
	if doc.editor == nil {
		doc.editor = codeedit.New(doc.text, func() codeedit.Style {
			p := signal.Peek(m.Prefs)
			return codeedit.Style{
				FontSize:     p.FontSize * p.uiScaleFactor(),
				LineHeight:   p.LineHeight,
				CursorBlink:  p.CursorBlink,
				YieldChord:   m.yieldKeyToKeymap,
				InterceptKey: m.interceptKeymapTabFromWidget,
				SuppressIME:  m.shouldSuppressKeymapIME,
				RouteText:    m.routeKeymapText,
			}
		}).
			Colors(m.docColors(id)).
			OnChange(func(text string) { m.docEdited(id, text) })
		m.syncEditor(id)
		m.goToLine(id)
	}
	return doc.editor
}

// syncEditor brings a file's editor up to the text read: its language's
// comment and tabs, and the caret's line for the status line.
func (m *model) syncEditor(id string) {
	doc := m.layout.docModel(id)
	d, _ := m.doc(id)
	if l, ok := m.hl.languageFor(d.Path, signal.Peek(doc.text)); ok {
		doc.editor.Comment(l.Comment).TabSize(l.TabSize)
	}
	doc.editor.Publish()
}

// docStatus is the line under a file's tab: its size and lines, and its
// language, line endings and where the caret is; for Markdown, the
// switch between its source and its page. What does not fit a narrow
// pane is left out, the line endings first and the caret last.
func docStatus(m *model, id string, info ggui.Readable[docInfo], state ggui.Readable[string]) ggui.Widget {
	doc := m.layout.docModel(id)
	label := func(s string) ggui.Widget { return muted(widget.Text(s).Size(12).NoWrap()) }
	// shown is an item for the states it shows in.
	shown := func(fn func() string, states ...string) ggui.Widget {
		return ggui.Reactive(func() ggui.Widget {
			if !slices.Contains(states, signal.Get(state)) {
				return widget.EmptyBox()
			}
			return label(fn())
		})
	}
	size := shown(func() string {
		if d := signal.Get(info); d.Binary {
			return byteSize(d.Size)
		}
		return byteSize(int64(len(signal.Get(doc.text))))
	}, "text", "preview", "binary")
	editor := m.docEditor(id)
	lines := shown(func() string { return Tf("%d lines", signal.Get(editor.Caret).Lines) }, "text", "preview")
	lang := shown(func() string {
		signal.Get(m.ext.Installed) // the language may come from one installed later
		if l, ok := m.hl.languageFor(signal.Get(info).Path, signal.Peek(doc.text)); ok {
			return l.Name
		}
		return ""
	}, "text")
	ending := shown(func() string {
		signal.Get(info) // read again with the file
		if doc.crlf {
			return "CRLF"
		}
		return "LF"
	}, "text")
	caret := shown(func() string {
		c := signal.Get(editor.Caret)
		pos := Tf("Ln %d, Col %d", c.Line, c.Col)
		if c.Selected > 0 {
			pos += " " + Tf("(%d selected)", c.Selected)
		}
		return pos
	}, "text")
	row := &statusRow{gap: 14, split: 2, items: []ggui.Widget{size, lines, lang, ending, caret}, drop: []int{3, 2, 1, 0, 4}}
	if d, _ := m.doc(id); isMarkdown(d.Name()) {
		row.items = append(row.items, glyphSwitch(doc.preview, "pencil", "book-open", T("Preview"), T("Edit"), T("Toggle edit and preview")))
	}
	return widget.Box(surface.Widget(row)).Pad(0, 8, 0, 14).Height(statusHeight).Fill(skin.Surface0)
}

// statusRow lays out a status line: its items before split at the left,
// the rest at the right, centred in its height, and while they do not
// fit, leaves out items in the order drop gives.
type statusRow struct {
	items []ggui.Widget
	split int
	drop  []int
	gap   float64

	sizes []ggui.Size
	shown []bool
}

func (r *statusRow) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	r.sizes = make([]ggui.Size, len(r.items))
	r.shown = make([]bool, len(r.items))
	total := 0.0
	count := 0
	for i, it := range r.items {
		r.sizes[i] = ggui.MeasureWidget(it, ggui.Loose(ggui.Sz(math.Inf(1), c.MaxH)), env)
		if r.sizes[i].W > 0 {
			r.shown[i] = true
			total += r.sizes[i].W
			count++
		}
	}
	width := func() float64 { return total + r.gap*float64(max(count-1, 0)) + r.gap }
	for _, i := range r.drop {
		if width() <= c.MaxW {
			break
		}
		if r.shown[i] {
			r.shown[i] = false
			total -= r.sizes[i].W
			count--
		}
	}
	return c.Constrain(ggui.Sz(c.MaxW, c.MaxH))
}

func (r *statusRow) Paint(dst *ggui.Canvas, rect ggui.Rect) {
	place := func(i int, x float64) {
		s := r.sizes[i]
		dst.Paint(r.items[i], ggui.Rct(ggui.Pt(x, rect.Origin.Y+(rect.Size.H-s.H)/2), s))
	}
	x := rect.Origin.X
	for i := 0; i < r.split; i++ {
		if r.shown[i] {
			place(i, x)
			x += r.sizes[i].W + r.gap
		}
	}
	x = rect.Origin.X + rect.Size.W
	for i := len(r.items) - 1; i >= r.split; i-- {
		if r.shown[i] {
			x -= r.sizes[i].W
			place(i, x)
			x -= r.gap
		}
	}
}

// statusHeight is the height of the line under a file's tab.
const statusHeight = 30

// togglePreview flips a Markdown file between its source and its page.
func (m *model) togglePreview(id string) {
	d, _ := m.doc(id)
	if doc := m.layout.docModel(id); doc != nil && isMarkdown(d.Name()) {
		owner := signal.Peek(m.overlays.FindOwner)
		keepFind := m.findActiveFor(owner, id)
		if keepFind {
			if signal.Peek(doc.preview) {
				if doc.mdFind != nil {
					doc.mdFind.EndFind()
				}
			} else if doc.editor != nil {
				doc.editor.EndFind()
			}
		}
		signal.Toggle(doc.preview)
		if keepFind {
			m.findFocusFor(owner).Focus()
		}
	}
}

// toggleSelectedPreview is togglePreview for the tab shown.
func (m *model) toggleSelectedPreview() { m.togglePreview(m.layout.peekActiveTab()) }

// previewLabel names what togglePreview does to a file now.
func previewLabel(doc *document) string {
	if signal.Peek(doc.preview) {
		return "Edit Markdown source"
	}
	return "Show Markdown preview"
}

func docBanner(msg string, actions ...ggui.Widget) ggui.Widget {
	row := append([]ggui.Widget{icon("info").Size(14), widget.Expanded(widget.Text(msg).Size(12.5))}, actions...)
	return widget.Column(
		widget.Box(widget.Row(row...).Gap(10)).Pad(6, 12).Fill(skin.Surface2),
		hline(),
	).Stretch()
}

// docHeader is the workspace header over a file: its name and where it
// is, and its actions.
func docHeader(m *model, id string, d docInfo) ggui.Widget {
	host, path := nodeName(m.sessions.peekNodes(), d.Node), prettyPath(d.Path)
	state := ""
	switch {
	case d.Saving:
		state = T("Saving…")
	case d.Dirty:
		state = T("Edited")
	}
	return widget.Row(
		widget.Text(d.Name()).Size(13.5).Weight(ggui.WeightMedium).NoWrap(),
		widget.Expanded(widget.HugY(widget.Align(whereCrumb(host, path)).Left())),
		muted(widget.Text(state).Size(12.5).NoWrap()),
		iconMenu(ui.MenuWith(icon("ellipsis"), docHeaderMenuItems(m, id, d)...).Name(T("File actions")), 6),
	).Gap(10)
}

// docLine is the line the caret is on in a file's tab, 0 before its
// editor is made.
func (m *model) docLine(id string) int {
	if doc := m.layout.docModel(id); doc != nil && doc.editor != nil {
		return signal.Peek(doc.editor.Caret).Line
	}
	return 0
}

// docColors is what colours a file's text: its language's highlighting,
// found again when the extensions installed change.
func (m *model) docColors(id string) func(string, int, int, skin.Palette) []styleSpan {
	var ds *docSyntax
	gen := -1
	return func(text string, from, to int, pal skin.Palette) []styleSpan {
		if gen != m.ext.langGen {
			gen = m.ext.langGen
			d, _ := m.doc(id)
			l, ok := m.hl.languageFor(d.Path, text)
			switch {
			case !ok:
				ds = nil
			case ds == nil || ds.lang.Key != l.Key || !strings.HasPrefix(l.Key, "builtin:"):
				ds = m.syntaxFor(l)
			}
		}
		if ds == nil {
			return nil
		}
		return ds.colorsIn(text, from, to, pal)
	}
}
