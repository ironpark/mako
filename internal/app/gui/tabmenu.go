package gui

import (
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// docActionMenuItems builds the shared action list for an open file tab's
// right-click context menu and the docHeader "File actions" menu.
func docActionMenuItems(m *model, owner, id string, d docInfo, includeKeep bool, closeLabel string, closeFn func()) []ui.MenuEntry {
	var items []ui.MenuEntry
	if includeKeep && d.Preview {
		items = append(items, ui.MenuItem(T("Keep tab"), func(ggui.UI) { m.keepDoc(id) }))
	}
	if !d.ReadOnly() {
		items = append(items, ui.MenuItem(T("Save"), func(ggui.UI) { m.saveDoc(id, false) }).
			Shortcut(chordLabel(m.shortcutChord("save_file"))).Disabled(!d.Dirty))
	}
	if doc := m.layout.docModel(id); doc != nil && isMarkdown(d.Name()) {
		label := T("Show Markdown preview")
		if signal.Peek(doc.preview) {
			label = T("Edit Markdown source")
		}
		items = append(items, ui.MenuItem(label, func(ggui.UI) { m.togglePreview(id) }).
			Shortcut(chordLabel(m.shortcutChord("toggle_preview"))))
	}
	if !d.Binary && !d.PDF() && !d.Loading && d.Err == "" {
		items = append(items, ui.MenuItem(T("Find…"), func(ggui.UI) { m.openFindForTab(owner, id) }).
			Shortcut(chordLabel(m.shortcutChord("find_in_session"))))
	}
	items = append(items,
		ui.MenuItem(T("Reload from disk"), func(ggui.UI) { m.readDoc(id) }),
		ui.MenuSeparator(),
	)
	items = append(items, m.pathExternalMenuItems(d.Node, d.Path, false, d.Root.Path, func() int { return m.docLine(id) }, m.toastEditorErr)...)
	items = append(items, ui.MenuSeparator())
	items = append(items, m.pathCopyMenuItems(d.Node, d.Path, d.Root.Path)...)
	items = append(items, ui.MenuSeparator(), ui.MenuItem(closeLabel, signal.Action(closeFn)))
	return items
}

// docTabMenu wraps an open file tab with its right-click context menu.
func docTabMenu(m *model, w ggui.Widget, owner, id string, closeFn func()) ggui.Widget {
	cm := ui.ContextMenuFunc(w, func() []ui.MenuEntry {
		d, ok := m.doc(id)
		if !ok {
			return nil
		}
		return docActionMenuItems(m, owner, id, d, true, T("Close"), closeFn)
	}).Key("doc-tab-menu:" + id)
	if d, ok := m.doc(id); ok && d.Name() != "" {
		cm.Name(Tf("%s actions", d.Name()))
	}
	return cm
}

// docHeaderMenuItems returns the "File actions" menu entries for docHeader.
func docHeaderMenuItems(m *model, id string, d docInfo) []ui.MenuEntry {
	return docActionMenuItems(m, "", id, d, false, T("Close file"), func() { m.askCloseDoc(id) })
}

// diffTabMenu wraps an open diff tab with its right-click context menu.
func diffTabMenu(m *model, w ggui.Widget, id string, closeFn func()) ggui.Widget {
	cm := ui.ContextMenuFunc(w, func() []ui.MenuEntry {
		d, ok := m.layout.diffInfo(id)
		if !ok {
			return nil
		}
		var items []ui.MenuEntry
		if d.Preview {
			items = append(items, ui.MenuItem(T("Keep tab"), func(ggui.UI) { m.keepDiff(id) }))
		}
		if d.Repo != "" && d.File.GetPath() != "" {
			fullPath := joinPath(d.Repo, d.File.GetPath())
			if d.File.GetStatus() != protocol.GitDeleted {
				items = append(items, ui.MenuItem(T("Open file"), func(ggui.UI) {
					m.openItem(fileItem{
						Key:  dirKey(d.Root.Node, fullPath),
						Node: d.Root.Node,
						Path: fullPath,
						Name: baseName(fullPath),
					}, firstChange(d.Diff))
				}))
			}
			if len(items) > 0 {
				items = append(items, ui.MenuSeparator())
			}
			items = append(items, m.pathExternalMenuItems(d.Root.Node, fullPath, false, d.Repo, func() int { return firstChange(d.Diff) }, m.toastEditorErr)...)
			items = append(items, ui.MenuSeparator())
			items = append(items, m.pathCopyMenuItems(d.Root.Node, fullPath, d.Repo)...)
		}
		if len(items) > 0 {
			items = append(items, ui.MenuSeparator())
		}
		items = append(items, ui.MenuItem(T("Close"), signal.Action(closeFn)))
		return items
	}).Key("diff-tab-menu:" + id)
	if d, ok := m.layout.diffInfo(id); ok && d.Name() != "" {
		cm.Name(Tf("%s actions", d.Name()))
	}
	return cm
}
