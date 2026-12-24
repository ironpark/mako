package gui

import (
	"context"
	"image/color"
	"path/filepath"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Files and folders reach the window two ways: dragged from the desktop,
// which ggui delivers as a DropEvent, and dragged from the Files tab, as a
// pathDrag. On a terminal they are typed as paths; on a chat, or a new
// session's tab, they are attached to its message; on a folder of the
// Files tab, or of a node's file browser, they are copied into it, and one
// dragged within the tab is moved there. Anywhere else a file opens in a
// tab, and a folder opens a new session in it.

// pathDrag is a file or folder of the Files tab being dragged, or copied
// or cut for Paste.
type pathDrag struct {
	Node, Path string
	Dir        bool
	Cut        bool // for Paste, moved rather than copied
}

// dropFolder opens the files dropped where nothing else takes them, each
// in a tab, or the New session dialog on the first folder dropped.
func (m *model) dropFolder(ev ggui.DropEvent) {
	self := m.sessions.selfID()
	for _, f := range ev.Files {
		if f.Path == "" {
			continue
		}
		if f.Dir {
			m.openNew("", f.Path)
			return
		}
		m.openItem(fileItem{Key: dirKey(self, f.Path), Node: self, Path: f.Path, Name: filepath.Base(f.Path)}, 0)
	}
}

// copyInto copies the files and folders at paths on this machine into the
// folder dir on node, saying how it went in a toast, and reads the folder
// again.
func (m *model) copyInto(node, dir string, paths []string) {
	if len(paths) == 0 {
		return
	}
	if err := m.canTransfer(node); err != nil {
		m.toaster.Push(ui.Toast(Tf("Could not copy to %s", baseName(dir)), nodeErr(err)).Destructive())
		return
	}
	remote := m.remoteID(node)
	copying := m.toaster.Push(ui.Toast(Tf("Copying %s to %s…", filesLabel(paths), baseName(dir)), "").Duration(0))
	fetch(m, copyTimeout, func(ctx context.Context, c *client.Client) (struct{}, error) {
		return struct{}{}, upload(ctx, c, remote, dir, paths, &transfer{})
	}, func(_ struct{}, err error) {
		m.toaster.Dismiss(copying)
		m.loadDir(node, dir, true)
		if err != nil {
			m.toaster.Push(ui.Toast(Tf("Could not copy to %s", baseName(dir)), nodeErr(err)).Destructive())
		}
	})
}

// copyTimeout bounds a copy the Files tab starts, which shows no progress.
const copyTimeout = 30 * time.Minute

// moveInto moves a file or folder dragged within the Files tab into the
// folder dir, on the same node.
func (m *model) moveInto(d pathDrag, dir fileItem) {
	if d.Node != dir.Node || parentDir(d.Path) == dir.Path || d.Path == dir.Path ||
		strings.HasPrefix(dir.Path, d.Path+pathSep(d.Path)) {
		return // where it is, or into itself
	}
	req := &protocol.FileOp{NodeId: m.remoteID(d.Node), Op: protocol.FileRename, Path: d.Path, To: joinPath(dir.Path, baseName(d.Path))}
	fetch(m, 15*time.Second, func(ctx context.Context, c *client.Client) (*protocol.File, error) {
		return c.FileOp(ctx, req)
	}, func(_ *protocol.File, err error) {
		if err != nil {
			signal.Set(m.files.Note, nodeErr(err))
			return
		}
		m.loadDir(d.Node, parentDir(d.Path), true)
		m.loadDir(dir.Node, dir.Path, true)
	})
}

// litDrop makes w, a folder's row, take files dropped from the desktop,
// which go to drop, and when moved is set, rows of the Files tab dragged
// onto it. It is lit while they are over it.
func litDrop(w ggui.Widget, moved func(pathDrag), drop func([]string)) ggui.Widget {
	over := ggui.State(false)
	lit := ggui.View(over, func(o bool) ggui.Widget {
		if o {
			return widget.Box(w).Fill(skin.Surface3).Radius(4)
		}
		return w
	})
	return dropOn(lit, over, moved, drop)
}

// dropOn makes w take files dropped from the desktop, which go to drop,
// and when moved is set, rows of the Files tab. over is whether they are
// held over it.
func dropOn(w ggui.Widget, over *ggui.StateValue[bool], moved func(pathDrag), drop func([]string)) ggui.Widget {
	var out ggui.Widget = widget.Pointer(w).OnDropHover(signal.Setter(over)).OnDrop(func(ev ggui.DropEvent) {
		signal.Set(over, false)
		drop(ev.Paths())
	})
	if moved != nil {
		out = widget.DropZone(out, func(d widget.Dropped[pathDrag]) {
			signal.Set(over, false)
			moved(d.Value)
		}).OnHover(signal.Setter(over))
	}
	return out
}

// framed draws a frame around w, a whole chat or new session's tab, while
// files are held over it: white in the dark theme, near black in the light.
func framed(w ggui.Widget, over ggui.Readable[bool]) ggui.Widget {
	return ggui.View(over, func(o bool) ggui.Widget { return surface.Widget(&dropFrame{child: w, over: o}) })
}

type dropFrame struct {
	child  ggui.Widget
	over   bool
	border color.Color
}

func (f *dropFrame) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	f.border = ggui.ResolveColor(skin.Fg, env)
	return ggui.MeasureWidget(f.child, c, env)
}

func (f *dropFrame) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(f.child, r)
	if f.over {
		dst.StrokeRoundRect(ggui.Rct(r.Origin.Add(ggui.Pt(4, 4)), ggui.Sz(r.Size.W-8, r.Size.H-8)), 8, 1.5, f.border)
	}
}

// folderDrop makes w, a folder of the Files tab, take files: from the
// desktop, copied in, and from the tab, moved in on the same node and
// copied from another.
func folderDrop(m *model, w ggui.Widget, dir fileItem) ggui.Widget {
	return litDrop(w, func(d pathDrag) { m.dropInto(d, dir) }, func(paths []string) { m.copyInto(dir.Node, dir.Path, paths) })
}

// chatDrop makes w, session id's chat, take files dropped anywhere on it,
// from the desktop or the Files tab: they go with the message being
// written. The whole chat is framed while they are over it.
func chatDrop(m *model, id string, state *chatState, w ggui.Widget) ggui.Widget {
	return dropOn(framed(w, state.dropOver), state.dropOver, func(d pathDrag) { m.attachDragged(id, d) },
		func(paths []string) {
			if len(paths) == 0 {
				return
			}
			m.openAgent(id, "") // a subagent's conversation has no message box to show them
			m.attachLocal(id, paths)
		})
}

// attachDragged attaches a row of the Files tab to session id's draft: a
// file of the session's own node as it is, and one of this machine as one
// dropped from the desktop. One of a third node is refused.
func (m *model) attachDragged(id string, d pathDrag) {
	if d.Path == "" {
		return
	}
	s, ok := m.session(id)
	if !ok {
		return
	}
	switch {
	case m.remoteID(d.Node) == m.remoteID(s.GetNodeId()):
		m.openAgent(id, "")
		m.attachTo(id, []string{d.Path})
	case m.onThisMachine(d.Node):
		m.openAgent(id, "")
		m.attachLocal(id, []string{d.Path})
	default:
		m.toaster.Push(ui.Toast(Tf("Could not attach %s", baseName(d.Path)), T("Only files on this computer or on the session's own node can be attached.")).Destructive())
	}
}

// dropInto takes a row of the Files tab dropped on the folder dir: moved
// there on its own node, copied there from another.
func (m *model) dropInto(d pathDrag, dir fileItem) {
	if d.Node == dir.Node {
		m.moveInto(d, dir)
		return
	}
	m.placeFile(d, dir)
}

// shellQuote writes a path as a shell reads it back: as it is when it has
// nothing a shell would split or expand, else in single quotes.
func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+=:,@%~", r) || r > 0x7f)
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shellPaths is paths quoted for a shell, each followed by a space, as a
// terminal types the files dropped on it.
func shellPaths(paths []string) string {
	var b strings.Builder
	for _, p := range paths {
		b.WriteString(shellQuote(p))
		b.WriteByte(' ')
	}
	return b.String()
}
